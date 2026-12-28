package onboard

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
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
		siteSuffix := ""
		if strings.TrimSpace(u.CloudAccountSite) != "" {
			siteSuffix = ", " + common.RoleDisplayCell(u.CloudAccountSite)
		}
		linkSuffix := ""
		if strings.TrimSpace(u.SSOLoginURL) == "" {
			linkSuffix = " [no SSO login URL]"
		}
		fmt.Fprintf(out, "[%d] %s (%s%s) / %s (UID %s)%s\n", len(choices), common.RoleDisplayCell(u.CloudAccountName), u.CloudAccountExternalId, siteSuffix, common.RoleDisplayCell(u.CloudAccountUserName), u.CloudAccountUserExternalId, linkSuffix)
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
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("no SSO login URL is currently available for the selected RAM user; verify user SSO and instance default domain configuration")
	}
	u, err := url.Parse(raw)
	// The discovery issuer can use the instance default domain even for a custom alias.
	iss, _ := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" ||
		!samlEntry.MatchString(u.EscapedPath()) || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid or untrusted RAM user SSO entry")
	}
	if !strings.EqualFold(u.Host, instance) && (iss == nil || iss.Scheme != "https" || !strings.EqualFold(u.Host, iss.Host)) {
		return nil, fmt.Errorf("invalid or untrusted RAM user SSO entry; if you used a custom alias domain, retry with the instance default domain via --instance <default-domain>")
	}
	return u, nil
}

func ramAuthorizationContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func ramProfileName(prefix, instanceID string, user ramUser) string {
	// Only the label is normalized. Bind the suffix to the complete identity.
	id := sha256.Sum256([]byte(instanceID + "\x00" + user.CloudAccountExternalId + "\x00" + user.CloudAccountUserExternalId))
	return fmt.Sprintf("%s-%s-%x", prefix, sanitizeName(user.CloudAccountUserName), id[:12])
}

func existingOAuthProfile(path, base string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	root, err := common.DecodeConfigObject(data)
	if err != nil {
		return nil
	}
	profiles, _ := root["profiles"].([]any)
	var match map[string]any
	for _, p := range profiles {
		m, _ := p.(map[string]any)
		key, _ := m["name"].(string)
		if key != "" && strings.EqualFold(key, base) {
			if match != nil || m["mode"] != "OAuth" {
				return nil
			}
			match = m
		}
	}
	return match
}

func promptOverwriteOAuthProfile(ctx context.Context, in *bufio.Reader, out io.Writer, name string, user ramUser) (bool, error) {
	fmt.Fprintf(out, "OAuth profile %q, new account %s / %s (UID %s) [y=replace, Enter/N=save as new, q=cancel]: ", name, user.CloudAccountExternalId, common.RoleDisplayCell(user.CloudAccountUserName), user.CloudAccountUserExternalId)
	// A terminal read cannot be interrupted by context cancellation. On a
	// signal the CLI exits without waiting for another line from stdin.
	answer := make(chan string, 1)
	go func() {
		defer close(answer)
		if line, err := in.ReadString('\n'); err == nil {
			answer <- strings.ToLower(strings.TrimSpace(line))
		}
	}()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case line, ok := <-answer:
		if ok {
			switch line {
			case "y", "yes":
				return true, nil
			case "", "n", "no":
				return false, nil
			}
		}
		return false, fmt.Errorf("profile confirmation cancelled")
	}
}

func onboardRAMUser(opts *onboardOptions, instance, instanceID, pop, issuer string, users []ramUser, result *onboardResult) error {
	result.Stage = "select_user"
	in := bufio.NewReader(os.Stdin)
	user, err := selectRAMUser(in, os.Stdout, users)
	if err != nil {
		return err
	}
	site, err := resolveRAMOAuthSite(user.CloudAccountSite)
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
	name := ramProfileName(prefix, instanceID, user)
	region := parseRegionFromPop(pop)
	if region == "" {
		region = site.region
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
	fmt.Printf("[4/4] Confirm official-cli (%s) for %s / %s in the same browser. If access is denied, ask your RAM admin to assign official-cli to this user.\n", site.siteType, user.CloudAccountExternalId, common.RoleDisplayCell(user.CloudAccountUserName))
	executable, err := exec.LookPath("aliyun")
	if err != nil {
		return err
	}
	ctx, stop := ramAuthorizationContext(context.Background())
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	profile, err := authorizeRAM(ctx, executable, entry, opts.separateSSO, region, user, utils.OpenUrl)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	result.Stage = "write_targets"
	existing := existingOAuthProfile(files[0], name)
	if existing != nil {
		overwrite, err := promptOverwriteOAuthProfile(ctx, in, os.Stdout, existing["name"].(string), user)
		if err != nil {
			return err
		}
		if !overwrite {
			existing = nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	saved, overwritten, err := saveRAMProfile(files[0], name, profile, existing)
	if err != nil {
		result.Targets = append(result.Targets, targetResult{Target: "aliyun-cli", Status: "failed", Files: files, ErrorCode: "configuration_write_failed"})
		return err
	}
	result.ProfileCount = 1
	result.Targets = append(result.Targets, targetResult{Target: "aliyun-cli", Status: "success", Files: files})
	if overwritten {
		utils.Stdout.Printf("Verified RAM user. Profile updated: %s\n  aliyun sts GetCallerIdentity --profile %s\n", saved, saved)
	} else {
		utils.Stdout.Printf("Verified RAM user. Profile saved: %s\n  aliyun sts GetCallerIdentity --profile %s\n", saved, saved)
	}
	return nil
}

func saveRAMProfile(path, base string, profile, confirmed map[string]any) (string, bool, error) {
	name := base
	overwritten := false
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
		matchIdx := -1
		matchName := ""
		matchIsOAuth := false
		for i, p := range profiles {
			m, _ := p.(map[string]any)
			key, _ := m["name"].(string)
			if key == "" {
				return nil, fmt.Errorf("invalid Alibaba Cloud CLI profile")
			}
			used[strings.ToLower(key)] = true
			if strings.EqualFold(key, base) {
				if confirmed != nil && matchIdx >= 0 {
					return nil, fmt.Errorf("ambiguous OAuth profile; retry with another prefix")
				}
				matchIdx = i
				matchName = key
				matchIsOAuth = m["mode"] == "OAuth"
			}
		}
		if confirmed != nil {
			if matchIdx < 0 || !matchIsOAuth || !reflect.DeepEqual(profiles[matchIdx], confirmed) {
				return nil, fmt.Errorf("OAuth profile changed during confirmation; retry")
			}
			for _, key := range []string{"region_id", "language", "output_format"} {
				if value, ok := confirmed[key].(string); ok && value != "" {
					profile[key] = value
				}
			}
			name = matchName
			overwritten = true
			profile["name"] = name
			profiles[matchIdx] = profile
			root["profiles"] = profiles
		} else {
			name = base
			overwritten = false
			for i := 2; used[strings.ToLower(name)]; i++ {
				name = fmt.Sprintf("%s-%d", base, i)
			}
			profile["name"] = name
			root["profiles"] = append(profiles, profile)
		}
		if root["current"] == nil || root["current"] == "" {
			root["current"] = name
		}
		return json.MarshalIndent(root, "", "  ")
	})
	return name, overwritten, err
}
