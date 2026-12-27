package common

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/aliyunidaas/alibaba-cloud-idaas/utils"
)

const (
	maxDiscoveryPages = 1000
	maxPageBytes      = 8 << 20
)

// Keep only diagnostics needed by the caller. Neither the request URL
// (which can contain a cursor) nor the response body belongs in an error.
type pageError struct {
	page, status          int
	name, code, requestID string
}

func (e *pageError) Error() string {
	return fmt.Sprintf("page %d failed (HTTP %d, error=%s, code=%s, request_id=%s)", e.page, e.status, e.name, e.code, e.requestID)
}

var diagnosticID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{0,256}$`)

func diagnostic(value, token, cursor string) string {
	if (token != "" && strings.Contains(value, token)) || (cursor != "" && strings.Contains(value, cursor)) {
		return "[redacted]"
	}
	if !diagnosticID.MatchString(value) {
		return "[invalid]"
	}
	return value
}

func firstDiagnostic(token, cursor string, candidates ...string) string {
	for _, value := range candidates {
		if value != "" {
			return diagnostic(value, token, cursor)
		}
	}
	return ""
}

// Only scalar error codes are safe to include in a diagnostic.
func pageCode(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var code string
	if json.Unmarshal(raw, &code) == nil {
		return code
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String()
	}
	return "[invalid]"
}

// fetchAllPages preserves the resource query and never returns partial data.
// A page can be empty even when another cursor follows.
func fetchAllPages[T any](client *http.Client, endpoint url.URL, accessToken string) ([]T, error) {
	items := []T{}
	seen := map[string]bool{}
	query := endpoint.Query()
	query.Set("maxResults", "100")
	query.Del("nextToken")
	for page := 1; ; page++ {
		endpoint.RawQuery = query.Encode()
		req, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("cannot build request for page %d", page)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("User-Agent", utils.UserAgent)
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("page %d request failed", page)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
		resp.Body.Close()
		cursor := query.Get("nextToken")
		requestID := firstDiagnostic(accessToken, cursor, resp.Header.Get("X-IDaaS-Request-ID"), resp.Header.Get("X-Acs-Request-Id"))
		if readErr != nil || len(body) > maxPageBytes {
			return nil, fmt.Errorf("page %d response unreadable or too large (request_id=%s)", page, requestID)
		}
		var wire struct {
			Entities     []T             `json:"entities"`
			NextToken    string          `json:"nextToken"`
			Success      *bool           `json:"success"`
			Error        string          `json:"error"`
			Code         json.RawMessage `json:"code"`
			RequestID    string          `json:"request_id"`
			PopRequestID string          `json:"RequestId"`
		}
		decodeErr := json.Unmarshal(body, &wire)
		if requestID == "" {
			requestID = firstDiagnostic(accessToken, cursor, wire.RequestID, wire.PopRequestID)
		}
		code := pageCode(wire.Code)
		failed := wire.Success != nil && !*wire.Success
		if resp.StatusCode != http.StatusOK || failed || wire.Error != "" || (code != "" && code != "null" && code != "200" && code != "0") {
			return nil, &pageError{page, resp.StatusCode, diagnostic(wire.Error, accessToken, cursor), diagnostic(code, accessToken, cursor), requestID}
		}
		if decodeErr != nil || wire.Entities == nil {
			return nil, fmt.Errorf("page %d returned an invalid response (request_id=%s)", page, requestID)
		}
		items = append(items, wire.Entities...)
		if wire.NextToken == "" {
			return items, nil
		}
		if seen[wire.NextToken] {
			return nil, fmt.Errorf("returned a repeated cursor; restart discovery (request_id=%s)", requestID)
		}
		if page == maxDiscoveryPages {
			return nil, fmt.Errorf("exceeded the client safety limit of %d pages (request_id=%s)", maxDiscoveryPages, requestID)
		}
		seen[wire.NextToken] = true
		query.Set("nextToken", wire.NextToken)
	}
}
