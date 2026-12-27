package common

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCloudUserDiscoveryPageLimit(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(fmt.Sprintf("overflow=%v", overflow), func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1000 && !overflow || calls > 1000 {
					fmt.Fprint(w, `{"entities":[{"cloudAccountUserId":"last"}]}`)
					return
				}
				fmt.Fprintf(w, `{"entities":[],"nextToken":"%d"}`, calls)
			}))
			defer srv.Close()
			got, err := DiscoverAccessibleCloudAccountUsers(srv.Client(), srv.URL, "instance", "test")
			if calls != 1000 {
				t.Fatalf("request count = %d", calls)
			}
			if overflow {
				if err == nil || got != nil || !strings.Contains(err.Error(), "1000") {
					t.Fatalf("expected safety limit, got %+v, %v", got, err)
				}
			} else if err != nil || got.TotalCount != 1 || got.Entities[0].CloudAccountUserId != "last" {
				t.Fatalf("missing last page: %+v, %v", got, err)
			}
		})
	}
}

func TestCloudUserDiscoveryResponseLimit(t *testing.T) {
	for _, size := range []int{8 << 20, 8<<20 + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const body = `{"entities":[]}`
				fmt.Fprint(w, body, strings.Repeat(" ", size-len(body)))
			}))
			defer srv.Close()
			got, err := DiscoverAccessibleCloudAccountUsers(srv.Client(), srv.URL, "instance", "test")
			if size == 8<<20 {
				if err != nil || got.Entities == nil || got.TotalCount != 0 {
					t.Fatalf("invalid empty result: %+v, %v", got, err)
				}
			} else if err == nil || got != nil || !strings.Contains(err.Error(), "too large") {
				t.Fatalf("expected oversized response rejection: %+v, %v", got, err)
			}
		})
	}
}

func TestCloudUserDiscoveryRejectsPartialResults(t *testing.T) {
	for _, tc := range []struct {
		name, body, hint string
		status           int
	}{
		{"null", `{"entities":null}`, "invalid response", 200},
		{"missing", `{}`, "invalid response", 200},
		{"malformed", `bad`, "invalid response", 200},
		{"code", `{"entities":[],"code":500}`, "code=500", 200},
		{"error", `{"error":"denied","entities":[]}`, "error=denied", 200},
		{"success-false", `{"success":false,"entities":[]}`, "page 2 failed", 200},
		{"cycle", `{"entities":[],"nextToken":"cursor-secret"}`, "repeated cursor", 200},
		{"reflected", `{"error":"access-secret","code":"access-secret","message":"access-secret"}`, "redacted", 500},
		{"cursor", `{"error":"echo.cursor-secret","code":"cursor-secret"}`, "redacted", 500},
		{"object-code", `{"entities":[],"code":{"detail":"private-data"}}`, "code=[invalid]", 200},
		{"invalid-diagnostic", `{"error":"bad\ncode"}`, "[invalid]", 400},
		{"invalid-token", `{"error":"invalid_access_token"}`, "--force-new", 401},
		{"unauthorized-scope", `{"error":"unauthorized_scope"}`, "cloud_account_user:read", 403},
		{"timeout", "", "request failed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					fmt.Fprint(w, `{"entities":[{"cloudAccountUserId":"first"}],"nextToken":"cursor-secret"}`)
					return
				}
				if tc.status == 0 {
					<-r.Context().Done()
					return
				}
				w.Header().Set("X-IDaaS-Request-ID", "request-2")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			client := srv.Client()
			client.Timeout = 500 * time.Millisecond
			got, err := DiscoverAccessibleCloudAccountUsers(client, srv.URL, "instance", "access-secret")
			srv.Close() // Wait for a timed-out handler before reading its request count.
			if got != nil || err == nil || calls != 2 || !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("expected page 2 failure: %+v, %v", got, err)
			}
			if strings.Contains(err.Error(), "access-secret") || strings.Contains(err.Error(), "cursor-secret") || strings.Contains(err.Error(), "private-data") ||
				tc.status != 0 && !strings.Contains(err.Error(), "request-2") {
				t.Fatal("unsafe or incomplete diagnostics")
			}
		})
	}
}

func TestDiscoveryRedactsCursorInRequestID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("nextToken") == "" {
			fmt.Fprint(w, `{"entities":[],"nextToken":"cursor-secret"}`)
			return
		}
		w.Header().Set("X-IDaaS-Request-ID", "prefix.cursor-secret")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	got, err := DiscoverAssumableRoles(srv.Client(), srv.URL, "instance", "access-secret")
	if got != nil || err == nil || !strings.Contains(err.Error(), "request_id=[redacted]") || strings.Contains(err.Error(), "cursor-secret") {
		t.Fatal("role discovery did not redact a reflected cursor")
	}
}

func TestInvalidDiscoveryEndpoint(t *testing.T) {
	client := &http.Client{}
	const malformed = "https://bad%ZZ"
	if got, err := DiscoverAssumableRoles(client, malformed, "test", "synthetic"); got != nil || err == nil {
		t.Fatal("invalid role endpoint accepted")
	}
	if got, err := DiscoverAccessibleCloudAccountUsers(client, malformed, "test", "synthetic"); got != nil || err == nil {
		t.Fatal("invalid cloud user endpoint accepted")
	}
}

func TestRoleDiscoveryPreservesHints(t *testing.T) {
	for name, hint := range map[string]string{
		"InvalidParameter.NextToken":      "restart discovery from the first page",
		"OperationDenied.BatchSizeExceed": "contact the administrator to review authorization volume",
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"error":%q,"request_id":"body-request-id"}`, name)
			}))
			defer srv.Close()
			got, err := DiscoverAssumableRoles(srv.Client(), srv.URL, "instance", "test")
			if got != nil || err == nil || !strings.Contains(err.Error(), hint) || !strings.Contains(err.Error(), "body-request-id") {
				t.Fatalf("missing role diagnostic: %v", err)
			}
		})
	}
}

func TestDiscoveryPopRequestIDFallbackAndOnboardErrors(t *testing.T) {
	t.Run("pop-header-fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Acs-Request-Id", "acs-header-1")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"Code":"InvalidAction.NotFound","RequestId":"acs-body-1"}`)
		}))
		defer srv.Close()
		got, err := DiscoverAccessibleCloudAccountUsers(srv.Client(), srv.URL, "instance", "access-secret")
		if got != nil || err == nil || !strings.Contains(err.Error(), "request_id=acs-header-1") {
			t.Fatalf("expected X-Acs-Request-Id fallback, got %v", err)
		}
	})
	t.Run("pop-body-fallback-and-redaction", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"Code":"Throttling","RequestId":"acs-body-2"}`)
		}))
		defer srv.Close()
		got, err := DiscoverAccessibleCloudAccountUsers(srv.Client(), srv.URL, "instance", "access-secret")
		if got != nil || err == nil || !strings.Contains(err.Error(), "request_id=acs-body-2") {
			t.Fatalf("expected POP RequestId body fallback, got %v", err)
		}
	})
	t.Run("pop-header-redacts-token", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Acs-Request-Id", "prefix.access-secret")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":"unauthorized_scope"}`)
		}))
		defer srv.Close()
		got, err := DiscoverAccessibleCloudAccountUsersForOnboard(srv.Client(), srv.URL, "instance", "access-secret")
		if got != nil || err == nil || !strings.Contains(err.Error(), "request_id=[redacted]") || strings.Contains(err.Error(), "access-secret") ||
			strings.Contains(err.Error(), "--scope") || !strings.Contains(err.Error(), "cloud_account_user:read") || !strings.Contains(err.Error(), "--force-new") {
			t.Fatalf("unexpected onboard 403 error: %v", err)
		}
	})
}
