package common

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// AccessibleCloudAccountUser is a visible binding. The browser's identity
// and current authorization determine whether console sign-in succeeds.
type AccessibleCloudAccountUser struct {
	CloudAccountId             string `json:"cloudAccountId"`
	CloudAccountName           string `json:"cloudAccountName"`
	CloudAccountDescription    string `json:"cloudAccountDescription,omitempty"`
	CloudAccountVendorType     string `json:"cloudAccountVendorType"`
	CloudAccountExternalId     string `json:"cloudAccountExternalId"`
	CloudAccountUserId         string `json:"cloudAccountUserId"`
	CloudAccountUserExternalId string `json:"cloudAccountUserExternalId"`
	CloudAccountUserName       string `json:"cloudAccountUserName"`
	SSOLoginURL                string `json:"ssoLoginUrl,omitempty"`
}

type AccessibleCloudAccountUserList struct {
	Entities   []AccessibleCloudAccountUser `json:"entities"`
	TotalCount int                          `json:"totalCount"`
}

// DiscoverAccessibleCloudAccountUsers lists the caller's bindings independently of roles.
func DiscoverAccessibleCloudAccountUsers(client *http.Client, endpoint, instanceID, accessToken string) (*AccessibleCloudAccountUserList, error) {
	u, err := url.Parse(strings.TrimRight(endpoint, "/") + "/v2/" + url.PathEscape(instanceID) + "/cloudAccountUsers/_/actions/listAccessibleCloudAccountUsers")
	if err != nil {
		return nil, fmt.Errorf("invalid cloud user discovery endpoint")
	}
	users, err := fetchAllPages[AccessibleCloudAccountUser](client, *u, accessToken)
	if err != nil {
		if page, ok := err.(*pageError); ok {
			const login = "run alibaba-cloud-idaas login --instance <domain> --force-new with the same --config, --client-id and --scope, then retry"
			switch {
			case page.status == http.StatusUnauthorized:
				return nil, fmt.Errorf("cloud user discovery %w: %s", err, login)
			case page.status == http.StatusForbidden && (page.name == "unauthorized_scope" || page.code == "unauthorized_scope"):
				return nil, fmt.Errorf("cloud user discovery %w: check client authorization and --scope for cloud_account_user:read first, then %s", err, login)
			}
		}
		return nil, fmt.Errorf("cloud user discovery %w", err)
	}
	return &AccessibleCloudAccountUserList{Entities: users, TotalCount: len(users)}, nil
}
