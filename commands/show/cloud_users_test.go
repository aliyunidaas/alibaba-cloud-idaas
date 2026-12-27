package show

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aliyunidaas/alibaba-cloud-idaas/commands/common"
	"github.com/aliyunidaas/alibaba-cloud-idaas/config"
	"github.com/aliyunidaas/alibaba-cloud-idaas/constants"
	"github.com/aliyunidaas/alibaba-cloud-idaas/utils"
	"github.com/urfave/cli/v2"
)

func TestShowDiscovery(t *testing.T) {
	const (
		customScope = "urn:cloud:idaas:pam|cloud_account_user:read offline_access"
		users       = "/v2/test-instance/cloudAccountUsers/_/actions/listAccessibleCloudAccountUsers"
		roles       = "/v2/test-instance/cloudAccountRoles/_/actions/listAssumableCloudAccountRoles"
	)
	for _, name := range []string{"public", "vpc-custom", "missing-link", "empty-json", "empty-text", "ambiguous", "unauthorized", "forbidden", "roles", "invalid-discovery", "missing-issuer"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("IDAAS_PROFILE", "")
			broker := filepath.Join(home, "broker.json")
			clientID, scope := common.DefaultClientId, common.DefaultPamScope
			action := "cloud-users"
			path := users
			if name == "vpc-custom" {
				clientID, scope = "custom-client", customScope
				path = "/vpc" + users
			} else if name == "roles" {
				action, path = "roles", roles
			}
			claims := fmt.Sprintf(`{"exp":%d,"sub":"synthetic"}`, time.Now().Add(time.Hour).Unix())
			token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".synthetic"
			var endpoint string
			calls := 0
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case common.DiscoveryPath:
					if name == "invalid-discovery" {
						fmt.Fprint(w, "invalid")
						return
					}
					if name == "missing-issuer" {
						fmt.Fprint(w, `{"instance_id":"test-instance"}`)
						return
					}
					fmt.Fprintf(w, `{"instance_id":"test-instance","default_authorization_server_issuer":"%s/oauth","developer_api_endpoint":{"internet":"%s","vpc":"%s/vpc"}}`, endpoint, endpoint, endpoint)
				case path:
					calls++
					q := r.URL.Query()
					if r.Method != "GET" || q.Get("maxResults") != "100" || r.Header.Get("Authorization") != "Bearer "+token ||
						r.Header.Get("User-Agent") != utils.UserAgent || (calls == 1 && q.Has("nextToken")) ||
						(calls == 2 && q.Get("nextToken") != "NT+/=&") || calls > 2 {
						t.Error("invalid page request")
					}
					if action == "roles" {
						if q.Get("includePermissionTemplateRoles") != "true" {
							t.Error("missing role mode")
						}
						if calls == 1 {
							fmt.Fprint(w, `{"entities":[{"cloudAccountRoleId":"a","createdByPermissionTemplate":true}],"nextToken":"NT+/=&"}`)
						} else {
							fmt.Fprint(w, `{"entities":[{"cloudAccountRoleId":"b","createdByPermissionTemplate":false},{"cloudAccountRoleId":"c"}]}`)
						}
						return
					}
					if q.Has("includePermissionTemplateRoles") {
						t.Error("role mode sent to user discovery")
					}
					writeUserPage(w, name, endpoint, calls)
				default:
					t.Errorf("unexpected authentication or console request: %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			endpoint = srv.URL
			before := prepareShowProfile(t, srv, broker, name, clientID, scope, token)
			args := []string{"idaas", "show", action, "--config", broker}
			if name == "vpc-custom" {
				args = append(args, "--instance", strings.TrimPrefix(endpoint, "https://"), "--client-id", clientID, "--scope", scope, "--vpc")
			} else if name != "missing-link" && name != "empty-text" {
				args = append(args, "--json")
			}
			var stdout, stderr bytes.Buffer
			app := &cli.App{Commands: []*cli.Command{BuildCommand()}, Writer: &stdout, ErrWriter: &stderr}
			err := app.Run(args)
			after, readErr := os.ReadFile(broker)
			if readErr != nil || !bytes.Equal(before, after) || strings.Contains(stdout.String(), token) || strings.Contains(stderr.String(), token) {
				t.Fatal("configuration changed or token exposed")
			}
			if name == "invalid-discovery" || name == "missing-issuer" {
				if err == nil || !strings.Contains(err.Error(), "discovery") || calls != 0 || stdout.Len() != 0 {
					t.Fatalf("expected failed discovery: %v", err)
				}
				return
			}
			if name == "ambiguous" {
				if err == nil || !strings.Contains(err.Error(), "ambiguous") || calls != 0 || stdout.Len() > 0 {
					t.Fatalf("expected disambiguation: %v", err)
				}
				return
			}
			if name == "unauthorized" || name == "forbidden" {
				if err == nil || calls != 2 || stdout.Len() != 0 || strings.Contains(err.Error(), token) ||
					!strings.Contains(err.Error(), "trace-2") || !strings.Contains(err.Error(), "--force-new") ||
					strings.Contains(err.Error(), "cloud_account_user:read") != (name == "forbidden") {
					t.Fatalf("wrong authentication failure: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkDiscoveryOutput(t, name, endpoint, &stdout, calls)
		})
	}
}

func prepareShowProfile(t *testing.T, srv *httptest.Server, broker, name, clientID, scope, token string) []byte {
	t.Helper()
	endpoint := srv.URL
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	prev := utils.RootCertificates
	utils.RootCertificates = cert
	t.Cleanup(func() { utils.RootCertificates = prev })
	provider := &config.OidcTokenProviderConfig{TokenType: "access_token", OidcTokenProviderDeviceCode: &config.OidcTokenProviderDeviceCodeConfig{
		Issuer: endpoint + "/oauth", ClientId: clientID, Scope: scope, AutoOpenUrl: true, ShowQrCode: true, SmallQrCode: true,
	}}
	content, err := (&utils.StringWithTime{CacheTime: time.Now().UnixMilli(), Content: token}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := utils.WriteCacheFileWithEncryption(constants.CategoryOidcToken, provider.GetCacheKey(), content); err != nil {
		t.Fatal(err)
	}
	cfg := &config.CloudCredentialConfig{Version: config.Version1, Profile: map[string]*config.CloudStsConfig{
		"context": {CloudAccount: &config.CloudAccountTokenConfig{InstanceId: "test-instance", AccessTokenProvider: provider}},
	}}
	if name == "ambiguous" {
		cfg.Profile["other"] = &config.CloudStsConfig{CloudAccount: &config.CloudAccountTokenConfig{AccessTokenProvider: &config.OidcTokenProviderConfig{
			OidcTokenProviderDeviceCode: &config.OidcTokenProviderDeviceCodeConfig{Issuer: endpoint + "/oauth", ClientId: "other"},
		}}}
	}
	before, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broker, before, 0600); err != nil {
		t.Fatal(err)
	}

	return before
}

func writeUserPage(w http.ResponseWriter, name, endpoint string, calls int) {
	switch name {
	case "empty-text", "empty-json":
		fmt.Fprint(w, `{"entities":[],"totalCount":99}`)
	case "missing-link":
		fmt.Fprint(w, `{"entities":[{"cloudAccountName":"test\naccount","cloudAccountUserName":"alice","cloudAccountUserId":"car_one","cloudAccountUserExternalId":"001"}]}`)
	case "public", "unauthorized", "forbidden":
		if calls == 1 {
			rows := make([]map[string]string, 100)
			for i := range rows {
				rows[i] = map[string]string{"cloudAccountUserId": fmt.Sprintf("car_%d", i), "cloudAccountUserExternalId": fmt.Sprint(i)}
			}
			json.NewEncoder(w).Encode(map[string]any{"entities": rows, "nextToken": "NT+/=&", "totalCount": 1})
			return
		}
		w.Header().Set("X-IDaaS-Request-ID", "trace-2")
		switch name {
		case "unauthorized":
			http.Error(w, `{"error":"invalid_access_token"}`, 401)
		case "forbidden":
			http.Error(w, `{"error":"unauthorized_scope"}`, 403)
		default:
			fmt.Fprint(w, `{"entities":[{"cloudAccountUserId":"car_100","cloudAccountUserExternalId":"100"}],"totalCount":1}`)
		}
	default:
		fmt.Fprintf(w, `{"entities":[{"cloudAccountId":"internal","cloudAccountName":"prod","cloudAccountVendorType":"alibaba_cloud","cloudAccountSite":"global","cloudAccountExternalId":"000123","cloudAccountUserId":"car_one","cloudAccountUserExternalId":"001","cloudAccountUserName":"alice","ssoLoginUrl":"%s/login/app/app%%2Ftest/saml2/sso"}]}`, endpoint)
	}
}

func checkDiscoveryOutput(t *testing.T, name, endpoint string, stdout *bytes.Buffer, calls int) {
	t.Helper()
	out := stdout.String()
	switch name {
	case "public":
		var list common.AccessibleCloudAccountUserList
		var keys map[string]any
		if json.Unmarshal(stdout.Bytes(), &list) != nil || json.Unmarshal(stdout.Bytes(), &keys) != nil ||
			len(keys) != 2 || list.TotalCount != 101 || len(list.Entities) != 101 || calls != 2 {
			t.Fatal("incomplete aggregate")
		}
		for i, u := range list.Entities {
			if u.CloudAccountUserId != fmt.Sprintf("car_%d", i) || u.CloudAccountUserExternalId != fmt.Sprint(i) {
				t.Fatal("order changed")
			}
		}
	case "roles":
		var list common.AssumableRoleList
		if json.Unmarshal(stdout.Bytes(), &list) != nil || list.TotalCount != 3 || len(list.Entities) != 3 || calls != 2 {
			t.Fatal("incomplete roles")
		}
		for i, want := range []string{"yes", "no", "unknown"} {
			if common.TemplateCreationLabel(list.Entities[i].CreatedByPermissionTemplate) != want {
				t.Fatal("role state changed")
			}
		}
	case "empty-json":
		if strings.TrimSpace(out) != `{"entities":[],"totalCount":0}` {
			t.Fatalf("invalid empty result: %s", out)
		}
	case "empty-text":
		if !strings.Contains(out, "No accessible cloud users") {
			t.Fatal("missing empty message")
		}
	case "missing-link":
		if !strings.Contains(out, "No console login link") || !strings.Contains(out, `test\naccount`) {
			t.Fatal("missing link or unsafe account display")
		}
	case "vpc-custom":
		for _, want := range []string{"browser identity", "prod", "alibaba_cloud", "site: global", "000123", "alice", "car_one", "UID: 001", endpoint + "/login/app/app%2Ftest/saml2/sso"} {
			if calls != 1 || !strings.Contains(out, want) {
				t.Errorf("unexpected sign-in output, missing %s", want)
			}
		}
	}
}
