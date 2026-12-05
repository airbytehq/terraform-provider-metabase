package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/flovouin/terraform-provider-metabase/metabase"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

var providerConfig = fmt.Sprintf(`
provider "metabase" {
  endpoint = "%s"
  username = "%s"
  password = "%s"
}
`,
	os.Getenv("METABASE_URL"),
	os.Getenv("METABASE_USERNAME"),
	os.Getenv("METABASE_PASSWORD"),
)

var providerApiKeyConfig = fmt.Sprintf(`
provider "metabase" {
	endpoint = "%s"
	api_key = "%s"
}
`,
	os.Getenv("METABASE_URL"),
	os.Getenv("METABASE_API_KEY"),
)

// The schema the tables of the sample database belong to. Until 0.62, Metabase bundled an H2 sample database, in which
// tables belong to the `PUBLIC` schema. From 0.63 onwards, the sample database is a SQLite one, in which tables belong
// to no schema at all. The test setup detects it and sets `METABASE_SAMPLE_SCHEMA` accordingly, an empty value being a
// valid (schema-less) result. The `PUBLIC` fallback only applies when the variable is not set at all.
var sampleDatabaseSchema = func() string {
	if schema, ok := os.LookupEnv("METABASE_SAMPLE_SCHEMA"); ok {
		return schema
	}

	return "PUBLIC"
}()

var testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"metabase": providerserver.NewProtocol6WithError(New("test")()),
}

var testAccMetabaseClient, _ = metabase.MakeAuthenticatedClientWithUsernameAndPassword(
	context.Background(),
	os.Getenv("METABASE_URL"),
	os.Getenv("METABASE_USERNAME"),
	os.Getenv("METABASE_PASSWORD"),
)

// Returns a provider configuration in which all values are known.
func makeKnownProviderConfig() MetabaseProviderModel {
	return MetabaseProviderModel{
		Endpoint: types.StringValue("https://metabase.example.com/api"),
		Username: types.StringValue("user@tests.com"),
		Password: types.StringValue("password"),
		ApiKey:   types.StringNull(),
		ExtraHeaders: types.MapValueMust(types.StringType, map[string]attr.Value{
			"CF-Access-Client-Id": types.StringValue("client-id"),
		}),
	}
}

func TestValidateProviderConfigIsKnown(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		update        func(data *MetabaseProviderModel)
		expectedPaths []string
	}{
		"known values": {
			update: func(data *MetabaseProviderModel) {},
		},
		"null optional values": {
			update: func(data *MetabaseProviderModel) {
				data.Username = types.StringNull()
				data.Password = types.StringNull()
				data.ApiKey = types.StringValue("api-key")
				data.ExtraHeaders = types.MapNull(types.StringType)
			},
		},
		"unknown endpoint": {
			update: func(data *MetabaseProviderModel) {
				data.Endpoint = types.StringUnknown()
			},
			expectedPaths: []string{"endpoint"},
		},
		"unknown credentials": {
			update: func(data *MetabaseProviderModel) {
				data.Username = types.StringUnknown()
				data.Password = types.StringUnknown()
				data.ApiKey = types.StringUnknown()
				data.SessionToken = types.StringUnknown()
			},
			expectedPaths: []string{"username", "password", "api_key", "session_token"},
		},
		"unknown extra headers": {
			update: func(data *MetabaseProviderModel) {
				data.ExtraHeaders = types.MapUnknown(types.StringType)
			},
			expectedPaths: []string{"extra_headers"},
		},
		"unknown extra header value": {
			update: func(data *MetabaseProviderModel) {
				data.ExtraHeaders = types.MapValueMust(types.StringType, map[string]attr.Value{
					"CF-Access-Client-Id":     types.StringValue("client-id"),
					"CF-Access-Client-Secret": types.StringUnknown(),
				})
			},
			expectedPaths: []string{"extra_headers"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			data := makeKnownProviderConfig()
			test.update(&data)

			diags := validateProviderConfigIsKnown(data)

			paths := errorPaths(diags)
			if len(paths) != len(diags) || !slices.Equal(paths, test.expectedPaths) {
				t.Fatalf("Expected errors on %v, got diagnostics: %v", test.expectedPaths, diags)
			}
		})
	}
}

func TestApplyEnvFallbacks(t *testing.T) {
	t.Setenv("METABASE_ENDPOINT", "https://env.example.com/api")
	t.Setenv("METABASE_API_KEY", "env-key")
	t.Setenv("METABASE_USERNAME", "env-user")
	t.Setenv("METABASE_PASSWORD", "env-password")
	t.Setenv("METABASE_SESSION_TOKEN", "env-session")

	tests := map[string]struct {
		config MetabaseProviderModel
		want   MetabaseProviderModel
	}{
		"fallback to environment": {
			want: MetabaseProviderModel{
				Endpoint:     types.StringValue("https://env.example.com/api"),
				ApiKey:       types.StringValue("env-key"),
				Username:     types.StringValue("env-user"),
				Password:     types.StringValue("env-password"),
				SessionToken: types.StringValue("env-session"),
			},
		},
		"configured API key and endpoint take precedence": {
			config: MetabaseProviderModel{
				Endpoint: types.StringValue("https://config.example.com/api"),
				ApiKey:   types.StringValue("config-key"),
			},
			want: MetabaseProviderModel{
				Endpoint: types.StringValue("https://config.example.com/api"),
				ApiKey:   types.StringValue("config-key"),
			},
		},
		"configured username picks login and fills missing password": {
			config: MetabaseProviderModel{
				Username: types.StringValue("config-user"),
			},
			want: MetabaseProviderModel{
				Endpoint: types.StringValue("https://env.example.com/api"),
				Username: types.StringValue("config-user"),
				Password: types.StringValue("env-password"),
			},
		},
		"configured session takes precedence": {
			config: MetabaseProviderModel{
				SessionToken: types.StringValue("config-session"),
			},
			want: MetabaseProviderModel{
				Endpoint:     types.StringValue("https://env.example.com/api"),
				SessionToken: types.StringValue("config-session"),
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.config.applyEnvFallbacks()
			for _, field := range []struct {
				name string
				got  types.String
				want types.String
			}{
				{"endpoint", test.config.Endpoint, test.want.Endpoint},
				{"api_key", test.config.ApiKey, test.want.ApiKey},
				{"username", test.config.Username, test.want.Username},
				{"password", test.config.Password, test.want.Password},
				{"session_token", test.config.SessionToken, test.want.SessionToken},
			} {
				if !field.got.Equal(field.want) {
					t.Errorf("Unexpected value for %s", field.name)
				}
			}
		})
	}
}

func TestValidateAuthentication(t *testing.T) {
	t.Parallel()

	credential := types.StringValue("test-credential")
	for _, test := range []struct {
		name    string
		config  MetabaseProviderModel
		wantErr bool
	}{
		{"api key", MetabaseProviderModel{ApiKey: credential}, false},
		{"login", MetabaseProviderModel{Username: credential, Password: credential}, false},
		{"session", MetabaseProviderModel{SessionToken: credential}, false},
		{"missing credentials", MetabaseProviderModel{}, true},
		{"incomplete login", MetabaseProviderModel{Username: credential}, true},
		{"session and api key", MetabaseProviderModel{SessionToken: credential, ApiKey: credential}, true},
		{"session and login", MetabaseProviderModel{SessionToken: credential, Username: credential, Password: credential}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if diags := test.config.validateAuthentication(); diags.HasError() != test.wantErr {
				t.Errorf("Unexpected authentication diagnostics: %v", diags)
			}
		})
	}
}

func TestAccSessionToken(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("Skipping Metabase acceptance test")
	}

	endpoint := os.Getenv("METABASE_URL")
	client, err := metabase.NewClientWithResponses(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.CreateSessionWithResponse(t.Context(), metabase.CreateSessionBody{
		Username: os.Getenv("METABASE_USERNAME"),
		Password: os.Getenv("METABASE_PASSWORD"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if session.JSON200 == nil {
		t.Fatalf("Session creation failed with status %d", session.StatusCode())
	}

	t.Setenv("METABASE_SESSION_TOKEN", session.JSON200.Id)
	t.Setenv("METABASE_API_KEY", "")
	t.Setenv("METABASE_USERNAME", "")
	t.Setenv("METABASE_PASSWORD", "")

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf("provider \"metabase\" { endpoint = %q }\n%s", endpoint, testAccCollectionsDataSourceArchived()),
				Check:  resource.TestCheckResourceAttrSet("data.metabase_collections.test", "collections.#"),
			},
		},
	})
}

func TestMakeClientOptions(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		extraHeaders    types.Map
		expectedHeaders map[string]string
		expectedPaths   []string
	}{
		"no extra headers": {
			extraHeaders: types.MapNull(types.StringType),
		},
		"extra headers": {
			extraHeaders: makeExtraHeaders(map[string]string{
				"CF-Access-Client-Id":     "client-id",
				"cf-access-client-secret": "client-secret",
			}),
			expectedHeaders: map[string]string{
				"CF-Access-Client-Id":     "client-id",
				"CF-Access-Client-Secret": "client-secret",
			},
		},
		"reserved headers": {
			extraHeaders: makeExtraHeaders(map[string]string{
				"CF-Access-Client-Id": "client-id",
				"Host":                "metabase.example.com",
				"content-type":        "text/plain",
			}),
			expectedPaths: []string{`extra_headers["Host"]`, `extra_headers["content-type"]`},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			options, diags := makeClientOptions(ctx, test.extraHeaders)

			paths := errorPaths(diags)
			if len(paths) != len(diags) || !slices.Equal(paths, test.expectedPaths) {
				t.Fatalf("Expected errors on %v, got diagnostics: %v", test.expectedPaths, diags)
			}
			if diags.HasError() {
				return
			}

			client, err := metabase.NewClient("https://metabase.example.com/api", options...)
			if err != nil {
				t.Fatalf("Failed to create the client: %v", err)
			}
			req := httptest.NewRequest(http.MethodGet, "https://metabase.example.com/api/table", nil)
			for _, editor := range client.RequestEditors {
				if err := editor(ctx, req); err != nil {
					t.Fatalf("Failed to edit the request: %v", err)
				}
			}
			if len(req.Header) != len(test.expectedHeaders) {
				t.Fatalf("Expected headers %v, got %v.", test.expectedHeaders, req.Header)
			}
			for name, value := range test.expectedHeaders {
				if got := req.Header.Get(name); got != value {
					t.Errorf("Expected the %s header to be %q, got %q.", name, value, got)
				}
			}
		})
	}
}

// Returns the extra headers provider attribute value for the given headers.
func makeExtraHeaders(headers map[string]string) types.Map {
	elements := make(map[string]attr.Value, len(headers))
	for name, value := range headers {
		elements[name] = types.StringValue(value)
	}

	return types.MapValueMust(types.StringType, elements)
}

// Returns the paths of the attributes the error diagnostics relate to.
func errorPaths(diags diag.Diagnostics) []string {
	var paths []string
	for _, d := range diags.Errors() {
		if withPath, ok := d.(diag.DiagnosticWithPath); ok {
			paths = append(paths, withPath.Path().String())
		}
	}

	return paths
}
