package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/flovouin/terraform-provider-metabase/internal/graphlock"
	"github.com/flovouin/terraform-provider-metabase/metabase"
)

// Ensures provider defined types fully satisfy framework interfaces.
var _ provider.Provider = &MetabaseProvider{}

// Handles Metabase-related resources.
type MetabaseProvider struct {
	// Version is set to the provider version on release, "dev" when the provider is built and ran locally, and "test"
	// when running acceptance testing.
	version string
}

// The Terraform model for the provider.
type MetabaseProviderModel struct {
	Endpoint     types.String `tfsdk:"endpoint"` // The URL to the Metabase API.
	Username     types.String `tfsdk:"username"` // The user name (or email address) to use to authenticate.
	Password     types.String `tfsdk:"password"` // The password to use to authenticate.
	ApiKey       types.String `tfsdk:"api_key"`  // The API key to use to authenticate. This can be used instead of a user name and password.
	SessionToken types.String `tfsdk:"session_token"`
	ExtraHeaders types.Map    `tfsdk:"extra_headers"` // Additional HTTP headers sent with every request to the Metabase API.
}

func (p *MetabaseProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "metabase"
	resp.Version = p.version
}

func (p *MetabaseProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: `The Metabase provider allows managing both metadata (collections, permissions groups) and actual visualizations (cards/questions and dashboards).

While most Terraform resources fully define the Metabase objects using attributes, the most complex ones (cards and dashboards) must be defined using JSON (and possibly templates).`,

		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				MarkdownDescription: "The URL to the Metabase API. Defaults to `METABASE_ENDPOINT`.",
				Optional:            true,
			},
			"username": schema.StringAttribute{
				MarkdownDescription: "The user name (or email address) to use to authenticate. Defaults to `METABASE_USERNAME` unless an API key or session token is configured.",
				Optional:            true,
			},
			"password": schema.StringAttribute{
				MarkdownDescription: "The password to use to authenticate. Defaults to `METABASE_PASSWORD` unless an API key or session token is configured.",
				Optional:            true,
				Sensitive:           true,
			},
			"api_key": schema.StringAttribute{
				MarkdownDescription: "The API key to use to authenticate. Defaults to `METABASE_API_KEY` unless a user name, password, or session token is configured.",
				Optional:            true,
				Sensitive:           true,
			},
			"session_token": schema.StringAttribute{
				MarkdownDescription: "An existing Metabase session token to use without signing in. Defaults to `METABASE_SESSION_TOKEN` unless an API key, user name, or password is configured.",
				Optional:            true,
				Sensitive:           true,
			},
			"extra_headers": schema.MapAttribute{
				MarkdownDescription: "Additional HTTP headers to send with every request to the Metabase API. Useful when Metabase sits behind a proxy that expects credentials of its own, for example a Cloudflare Access service token (`CF-Access-Client-Id` and `CF-Access-Client-Secret`).",
				ElementType:         types.StringType,
				Optional:            true,
				Sensitive:           true,
			},
		},
	}
}

func withEnvFallback(value types.String, name string) types.String {
	if value.IsNull() {
		if fallback := os.Getenv(name); fallback != "" {
			return types.StringValue(fallback)
		}
	}
	return value
}

func (data *MetabaseProviderModel) applyEnvFallbacks() {
	data.Endpoint = withEnvFallback(data.Endpoint, "METABASE_ENDPOINT")
	configuredApiKey := !data.ApiKey.IsNull()
	configuredLogin := !data.Username.IsNull() || !data.Password.IsNull()
	configuredSession := !data.SessionToken.IsNull()

	if !configuredApiKey && !configuredSession {
		data.Username = withEnvFallback(data.Username, "METABASE_USERNAME")
		data.Password = withEnvFallback(data.Password, "METABASE_PASSWORD")
	}
	if !configuredLogin && !configuredSession {
		data.ApiKey = withEnvFallback(data.ApiKey, "METABASE_API_KEY")
	}
	if !configuredLogin && !configuredApiKey {
		data.SessionToken = withEnvFallback(data.SessionToken, "METABASE_SESSION_TOKEN")
	}
}

func (data MetabaseProviderModel) validateAuthentication() diag.Diagnostics {
	var diags diag.Diagnostics
	login := !data.Username.IsNull() || !data.Password.IsNull()
	apiKey := !data.ApiKey.IsNull()
	session := !data.SessionToken.IsNull()

	switch {
	case (login && apiKey) || (login && session) || (apiKey && session):
		diags.AddError(
			"Metabase authentication methods conflict.",
			"Use only one method: api_key, session_token, or username and password.",
		)
	case !(apiKey || session || (!data.Username.IsNull() && !data.Password.IsNull())):
		diags.AddError(
			"Metabase credentials are missing or incomplete.",
			"Set api_key (METABASE_API_KEY), session_token (METABASE_SESSION_TOKEN), or both username and password (METABASE_USERNAME and METABASE_PASSWORD).",
		)
	}
	return diags
}

// Returns an error for each provider attribute whose value is unknown, which happens when it depends on a value only
// known after apply. The Metabase client cannot be created from such values.
func validateProviderConfigIsKnown(data MetabaseProviderModel) diag.Diagnostics {
	var diags diag.Diagnostics

	extraHeadersAreUnknown := data.ExtraHeaders.IsUnknown()
	for _, value := range data.ExtraHeaders.Elements() {
		extraHeadersAreUnknown = extraHeadersAreUnknown || value.IsUnknown()
	}

	attributes := []struct {
		name      string
		isUnknown bool
	}{
		{"endpoint", data.Endpoint.IsUnknown()},
		{"username", data.Username.IsUnknown()},
		{"password", data.Password.IsUnknown()},
		{"api_key", data.ApiKey.IsUnknown()},
		{"session_token", data.SessionToken.IsUnknown()},
		{"extra_headers", extraHeadersAreUnknown},
	}
	for _, attribute := range attributes {
		if !attribute.isUnknown {
			continue
		}

		diags.AddAttributeError(
			path.Root(attribute.name),
			"Unknown provider configuration value",
			fmt.Sprintf("%s must be known when configuring the provider, but it depends on a value only known after apply. Either set it statically, or apply the resources it depends on first (e.g. using -target).", attribute.name),
		)
	}

	return diags
}

// Headers that cannot be passed as extra headers, either because the Metabase client sets them itself, or because the
// Go HTTP client ignores them when they are set on the request headers.
var reservedHeaders = []string{"Content-Length", "Content-Type", "Host", "Transfer-Encoding"}

// Returns the client options corresponding to the extra headers set on the provider, if any. The headers are set on
// every request, including the session request made when authenticating with a username and password.
func makeClientOptions(ctx context.Context, extraHeaders types.Map) ([]metabase.ClientOption, diag.Diagnostics) {
	var diags diag.Diagnostics

	if extraHeaders.IsNull() {
		return nil, diags
	}

	headers := make(map[string]string, len(extraHeaders.Elements()))
	diags.Append(extraHeaders.ElementsAs(ctx, &headers, false)...)
	if diags.HasError() {
		return nil, diags
	}

	for _, name := range slices.Sorted(maps.Keys(headers)) {
		if slices.Contains(reservedHeaders, http.CanonicalHeaderKey(name)) {
			diags.AddAttributeError(
				path.Root("extra_headers").AtMapKey(name),
				"Unsupported extra header",
				fmt.Sprintf("The %s header cannot be passed as an extra header. It is either set by the provider itself, or ignored by its HTTP client.", name),
			)
		}
	}
	if diags.HasError() {
		return nil, diags
	}

	return []metabase.ClientOption{
		metabase.WithRequestEditorFn(func(ctx context.Context, req *http.Request) error {
			for name, value := range headers {
				req.Header.Set(name, value)
			}
			return nil
		}),
	}, diags
}

func (p *MetabaseProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data MetabaseProviderModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(validateProviderConfigIsKnown(data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.applyEnvFallbacks()
	if data.Endpoint.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(
			path.Root("endpoint"),
			"The Metabase API endpoint is missing.",
			"Set the endpoint attribute or the METABASE_ENDPOINT environment variable.",
		)
		return
	}

	resp.Diagnostics.Append(data.validateAuthentication()...)
	if resp.Diagnostics.HasError() {
		return
	}

	var err error
	var authenticatedClient *metabase.ClientWithResponses

	clientOptions, diags := makeClientOptions(ctx, data.ExtraHeaders)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	switch {
	case !data.Username.IsNull():
		authenticatedClient, err = metabase.MakeAuthenticatedClientWithUsernameAndPassword(
			ctx,
			data.Endpoint.ValueString(),
			data.Username.ValueString(),
			data.Password.ValueString(),
			clientOptions...,
		)
		if err != nil {
			resp.Diagnostics.AddError("Failed to create the Metabase client from username and password.", err.Error())
			return
		}
	case !data.ApiKey.IsNull():
		authenticatedClient, err = metabase.MakeAuthenticatedClientWithApiKey(
			ctx,
			data.Endpoint.ValueString(),
			data.ApiKey.ValueString(),
			clientOptions...,
		)
		if err != nil {
			resp.Diagnostics.AddError("Failed to create the Metabase client from the API key.", err.Error())
			return
		}
	default:
		authenticatedClient, err = metabase.MakeAuthenticatedClientWithSessionToken(
			data.Endpoint.ValueString(),
			data.SessionToken.ValueString(),
			clientOptions...,
		)
		if err != nil {
			resp.Diagnostics.AddError("Failed to create the Metabase client from the session token.", err.Error())
			return
		}
	}

	// Data sources only read from Metabase, and do not need the graph trackers.
	resp.DataSourceData = authenticatedClient
	resp.ResourceData = &metabaseResourceData{
		client:           authenticatedClient,
		collectionGraph:  graphlock.NewCollectionGraphTracker(),
		permissionsGraph: graphlock.NewPermissionsGraphTracker(),
	}
}

func (p *MetabaseProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewCardResource,
		NewCollectionGraphResource,
		NewCollectionPermissionResource,
		NewCollectionResource,
		NewContentTranslationResource,
		NewDashboardResource,
		NewDatabasePermissionResource,
		NewDatabaseResource,
		NewPermissionsGraphResource,
		NewPermissionsGroupResource,
		NewTableResource,
		NewUserResource,
	}
}

func (p *MetabaseProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewCollectionGraphDataSource,
		NewCollectionsDataSource,
		NewDatabaseDataSource,
		NewPermissionsGraphDataSource,
		NewTableDataSource,
		NewUserDataSource,
	}
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &MetabaseProvider{
			version: version,
		}
	}
}
