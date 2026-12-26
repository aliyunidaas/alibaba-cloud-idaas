package onboard

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aliyunidaas/alibaba-cloud-idaas/commands/common"
	"github.com/aliyunidaas/alibaba-cloud-idaas/utils"
)

type ramUser = common.AccessibleCloudAccountUser

func validateIdentityOptions(opts *onboardOptions) error {
	switch opts.identityType {
	case "", "role":
		if opts.separateSSO {
			return fmt.Errorf("--separate-sso requires --identity-type cloud-user")
		}
	case "cloud-user":
		if (opts.target != "" && opts.target != "aliyun-cli") || opts.awsRegion != "" {
			return fmt.Errorf("cloud-user currently only supports --target aliyun-cli without --aws-region")
		}
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			return fmt.Errorf("cloud-user currently requires macOS or Linux")
		}
		if _, err := exec.LookPath("aliyun"); err != nil {
			return fmt.Errorf("install Alibaba Cloud CLI with OAuth support first")
		}
	default:
		return fmt.Errorf("expected --identity-type role or cloud-user")
	}
	return nil
}

var validInstanceID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var numericID = regexp.MustCompile(`^[0-9]+$`)
var samlEntry = regexp.MustCompile(`^/login/app/[a-zA-Z0-9_-]+/saml2/sso$`)

func selectRAMUser(in *bufio.Reader, out io.Writer, users []ramUser) (ramUser, error) {
	var choices []ramUser
	for _, u := range users {
		if !strings.EqualFold(u.CloudAccountVendorType, vendorAlibaba) {
			continue
		}
		if !numericID.MatchString(u.CloudAccountExternalId) || !numericID.MatchString(u.CloudAccountUserExternalId) || strings.TrimSpace(u.CloudAccountUserName) == "" {
			return ramUser{}, fmt.Errorf("missing or invalid RAM user identity")
		}
		choices = append(choices, u)
		fmt.Fprintf(out, "[%d] %s (%s) / %s (UID %s)\n", len(choices), common.RoleDisplayCell(u.CloudAccountName), u.CloudAccountExternalId, common.RoleDisplayCell(u.CloudAccountUserName), u.CloudAccountUserExternalId)
	}
	if len(choices) == 0 {
		return ramUser{}, fmt.Errorf("no supported cloud users (currently Alibaba Cloud RAM only); check user SSO and employee bindings")
	}
	fmt.Fprint(out, "Select a RAM user (number): ")
	line, err := in.ReadString('\n')
	if err != nil && !(err == io.EOF && len(line) > 0) {
		return ramUser{}, fmt.Errorf("RAM user selection cancelled")
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(choices) {
		return ramUser{}, fmt.Errorf("select a number between 1 and %d", len(choices))
	}
	return choices[n-1], nil
}

func parseSSOEntry(raw, instance, issuer string) (*url.URL, error) {
	u, err := url.Parse(raw)
	// The discovery issuer can use the instance default domain even for a custom alias.
	iss, _ := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" ||
		(!strings.EqualFold(u.Host, instance) && (iss == nil || iss.Scheme != "https" || !strings.EqualFold(u.Host, iss.Host))) ||
		!samlEntry.MatchString(u.EscapedPath()) || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid or untrusted RAM user SSO entry")
	}
	return u, nil
}

func onboardRAMUser(opts *onboardOptions, instance, instanceID, pop, issuer string, users []ramUser, result *onboardResult) error {
	result.Stage = "select_user"
	in := bufio.NewReader(os.Stdin)
	user, err := selectRAMUser(in, os.Stdout, users)
	if err != nil {
		return err
	}
	entry, err := parseSSOEntry(user.SSOLoginURL, instance, issuer)
	if err != nil {
		return err
	}
	if !validInstanceID.MatchString(instanceID) {
		return fmt.Errorf("invalid instance ID")
	}
	prefix := opts.prefix
	if prefix == "" {
		prefix = "aliyun-user"
	}
	// Short labels are for display only. Identity checks always use full IDs.
	tail := func(id string) string { return id[max(0, len(id)-4):] }
	name := strings.Join([]string{prefix, sanitizeName(user.CloudAccountUserName), tail(instanceID), tail(user.CloudAccountExternalId), tail(user.CloudAccountUserExternalId)}, "-")
	region := parseRegionFromPop(pop)
	if region == "" {
		region = "cn-hangzhou"
	}
	files := targetFiles("aliyun-cli", nil)
	if len(files) != 1 {
		return fmt.Errorf("cannot determine Alibaba Cloud CLI configuration path")
	}
	result.Stage = "oauth"
	if opts.separateSSO {
		if err := utils.OpenUrl(entry.String()); err != nil {
			return fmt.Errorf("could not open RAM SSO")
		}
		fmt.Print("Confirm the selected RAM user in the browser, then press Enter to authorize: ")
		if _, err := in.ReadString('\n'); err != nil {
			return fmt.Errorf("SSO cancelled")
		}
	}
	fmt.Printf("[4/4] Confirm official-cli for %s / %s in the same browser. If access is denied, ask your RAM admin to assign official-cli to this user.\n", user.CloudAccountExternalId, common.RoleDisplayCell(user.CloudAccountUserName))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	executable, err := exec.LookPath("aliyun")
	if err != nil {
		return err
	}
	profile, err := authorizeRAM(ctx, executable, entry, opts.separateSSO, region, user, utils.OpenUrl)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	result.Stage = "write_targets"
	saved, err := saveRAMProfile(files[0], name, profile)
	if err != nil {
		return err
	}
	result.ProfileCount = 1
	result.Targets = append(result.Targets, targetResult{Target: "aliyun-cli", Status: "success", Files: files})
	utils.Stdout.Printf("Verified RAM user. Profile saved: %s\n  aliyun sts GetCallerIdentity --profile %s\n", saved, saved)
	return nil
}

func saveRAMProfile(path, base string, profile map[string]any) (string, error) {
	name := base
	err := common.UpdateConfigFile(path, func(data []byte) ([]byte, error) {
		root := map[string]any{}
		if len(data) > 0 {
			var err error
			root, err = common.DecodeConfigObject(data)
			if err != nil {
				return nil, fmt.Errorf("invalid Alibaba Cloud CLI configuration")
			}
		}
		var profiles []any
		if v, exists := root["profiles"]; exists {
			var ok bool
			profiles, ok = v.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid Alibaba Cloud CLI profiles")
			}
		}
		used := map[string]bool{}
		for _, p := range profiles {
			m, _ := p.(map[string]any)
			key, _ := m["name"].(string)
			if key == "" {
				return nil, fmt.Errorf("invalid Alibaba Cloud CLI profile")
			}
			used[strings.ToLower(key)] = true
		}
		for i := 2; used[strings.ToLower(name)]; i++ {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		profile["name"] = name
		root["profiles"] = append(profiles, profile)
		if root["current"] == nil || root["current"] == "" {
			root["current"] = name
		}
		return json.MarshalIndent(root, "", "  ")
	})
	return name, err
}
