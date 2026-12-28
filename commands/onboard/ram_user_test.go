package onboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v2"
)

const testSSO = "https://tenant.example/login/app/app_123/saml2/sso"
const testAuth = "https://signin.aliyun.com/oauth2/v1/auth?response_type=code&client_id=4038181954557748008&redirect_uri=http%3A%2F%2F127.0.0.1%3A12345%2Fcli%2Fcallback&state=synthetic&code_challenge=sample&code_challenge_method=S256"
const testAuthINTL = "https://signin.alibabacloud.com/oauth2/v1/auth?response_type=code&client_id=4103531455503354461&redirect_uri=http%3A%2F%2F127.0.0.1%3A12345%2Fcli%2Fcallback&state=synthetic&code_challenge=sample&code_challenge_method=S256"

func TestRAMSelection(t *testing.T) {
	users := []ramUser{
		{CloudAccountVendorType: "aws"},
		{CloudAccountVendorType: vendorAlibaba, CloudAccountSite: "china_mainland", CloudAccountExternalId: "123", CloudAccountUserId: "car_one", CloudAccountUserExternalId: "456", CloudAccountUserName: "alice\nname"},
		{CloudAccountVendorType: vendorAlibaba, CloudAccountSite: "global", CloudAccountExternalId: "123", CloudAccountUserId: "car_two", CloudAccountUserExternalId: "789", CloudAccountUserName: "bob", SSOLoginURL: testSSO},
	}
	var out bytes.Buffer
	got, err := selectRAMUser(bufio.NewReader(strings.NewReader("2\n")), &out, users)
	if err != nil || got.CloudAccountUserId != "car_two" || got.CloudAccountUserExternalId != "789" || strings.Contains(out.String(), "alice\nname") ||
		!strings.Contains(out.String(), "[no SSO login URL]") || !strings.Contains(out.String(), "global") {
		t.Fatalf("selection: %v %v out=%s", got, err, out.String())
	}
	for _, input := range []string{"", "0", "-1", "3", "invalid"} {
		if _, err = selectRAMUser(bufio.NewReader(strings.NewReader(input)), io.Discard, users); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	for _, list := range [][]ramUser{nil, users[:1], {{CloudAccountVendorType: vendorAlibaba}}, {{CloudAccountVendorType: vendorAlibaba, CloudAccountExternalId: "123", CloudAccountUserId: "456", CloudAccountUserName: "legacy"}}} {
		if _, err = selectRAMUser(bufio.NewReader(strings.NewReader("1")), io.Discard, list); err == nil {
			t.Error("expected no valid identity")
		}
	}
}

func TestRAMRelay(t *testing.T) {
	entry, err := parseSSOEntry(testSSO, "tenant.example", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = parseSSOEntry("", "tenant.example", ""); err == nil || !strings.Contains(err.Error(), "no SSO login URL") {
		t.Fatalf("expected missing SSO URL error, got %v", err)
	}
	if _, err = parseSSOEntry(strings.Replace(testSSO, "tenant", "default", 1), "custom.example", "https://custom.example/oauth"); err == nil || !strings.Contains(err.Error(), "--instance <default-domain>") {
		t.Fatalf("expected default-domain hint on host mismatch, got %v", err)
	}
	for _, bad := range []string{"http://tenant.example/login/app/app_123/saml2/sso", testSSO + "?RelayState=foo", testSSO + "#bad", strings.Replace(testSSO, "tenant", "wrong", 1), strings.Replace(testSSO, "tenant", "x@tenant", 1)} {
		if _, err = parseSSOEntry(bad, "tenant.example", ""); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, bad := range []string{testAuth + "&state=duplicate", strings.Replace(testAuth, "signin.", "other.", 1), strings.Replace(testAuth, "4038181954557748008", "1", 1), strings.Replace(testAuth, "127.0.0.1", "host", 1), testAuthINTL} {
		if _, err = ramBrowserURL(entry, bad, false, ramSiteCN); err == nil {
			t.Error("accepted invalid CN OAuth URL")
		}
	}
	if _, err = ramBrowserURL(entry, testAuth, false, ramSiteINTL); err == nil {
		t.Error("accepted CN OAuth URL for INTL site")
	}
	target, err := ramBrowserURL(entry, testAuth, false, ramSiteCN)
	u, _ := url.Parse(target)
	if err != nil || u.Query().Get("RelayState") != testAuth || entry.String() != testSSO {
		t.Fatal("bad nested CN URL")
	}
	target, err = ramBrowserURL(entry, testAuthINTL, false, ramSiteINTL)
	u, _ = url.Parse(target)
	if err != nil || u.Query().Get("RelayState") != testAuthINTL || entry.String() != testSSO {
		t.Fatal("bad nested INTL URL")
	}
	if target, err = ramBrowserURL(entry, testAuth, true, ramSiteCN); err != nil || target != testAuth {
		t.Fatal("bad separate flow")
	}
}

func TestRAMProfileIdentity(t *testing.T) {
	user := ramUser{CloudAccountUserName: "alice", CloudAccountExternalId: "15678", CloudAccountUserExternalId: "19012"}
	name := ramProfileName("aliyun-user", "inst-11234", user)
	for _, ids := range [][3]string{{"inst-21234", "15678", "19012"}, {"inst-11234", "25678", "19012"}, {"inst-11234", "15678", "29012"}} {
		user.CloudAccountExternalId, user.CloudAccountUserExternalId = ids[1], ids[2]
		if ramProfileName("aliyun-user", ids[0], user) == name {
			t.Fatal("different identities share a profile name")
		}
	}
}

func TestRAMConfirmationCancelled(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if yes, err := promptOverwriteOAuthProfile(ctx, bufio.NewReader(r), io.Discard, "user", ramUser{}); yes || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled prompt must return without input")
	}
}

func TestRAMProfileMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	existing := []byte(`{"current":"role","extra":123456789123456789,"profiles":[{"name":"role","mode":"External"},{"name":"user","mode":"OAuth","oauth_access_token":"old","region_id":"cn-beijing","language":"zh","output_format":"table","oauth_refresh_token":"obsolete"}]}`)
	if err := os.WriteFile(path, existing, 0600); err != nil {
		t.Fatal(err)
	}
	confirmed := existingOAuthProfile(path, "USER")
	if confirmed["name"] != "user" {
		t.Fatal("expected existing OAuth profile match")
	}
	if existingOAuthProfile(path, "role") != nil {
		t.Fatal("non-OAuth profile must not match")
	}
	for input, want := range map[string]string{"y\n": "overwrite", "\n": "append", "n\n": "append", "q\n": "cancel", "": "cancel", "y": "cancel"} {
		yes, err := promptOverwriteOAuthProfile(context.Background(), bufio.NewReader(strings.NewReader(input)), io.Discard, "user", ramUser{})
		if (err != nil) != (want == "cancel") || yes != (want == "overwrite") {
			t.Fatalf("unexpected confirmation for %q", input)
		}
	}
	// Overwrite existing OAuth profile in place when confirmed.
	name, overwritten, err := saveRAMProfile(path, "user", map[string]any{"mode": "OAuth", "oauth_access_token": "fresh", "region_id": "cn-hangzhou"}, confirmed)
	if err != nil || name != "user" || !overwritten {
		t.Fatalf("expected in-place overwrite, got %q %v %v", name, overwritten, err)
	}
	data, _ := os.ReadFile(path)
	if !bytes.Contains(data, []byte(`"fresh"`)) || bytes.Contains(data, []byte(`"old"`)) {
		t.Fatalf("expected refreshed OAuth profile in place: %s", data)
	}
	savedProfile := existingOAuthProfile(path, "user")
	if savedProfile["region_id"] != "cn-beijing" || savedProfile["language"] != "zh" || savedProfile["output_format"] != "table" || savedProfile["oauth_refresh_token"] != nil {
		t.Fatal("preferences lost or stale credentials retained")
	}
	if _, _, err := saveRAMProfile(path, "user", map[string]any{"mode": "OAuth"}, confirmed); err == nil {
		t.Fatal("accepted stale overwrite confirmation")
	}
	// Never overwrite a non-OAuth profile.
	if _, _, err := saveRAMProfile(path, "role", map[string]any{"mode": "OAuth"}, confirmed); err == nil {
		t.Fatal("expected changed provider to invalidate confirmation")
	}
	name, overwritten, err = saveRAMProfile(path, "role", map[string]any{"mode": "OAuth"}, nil)
	if err != nil || name != "role-2" || overwritten {
		t.Fatalf("must not overwrite non-OAuth profile: %q %v %v", name, overwritten, err)
	}
	// Append suffix when no overwrite was confirmed.
	name, overwritten, err = saveRAMProfile(path, "user", map[string]any{"mode": "OAuth"}, nil)
	if err != nil || name != "user-2" || overwritten {
		t.Fatalf("expected user-2 suffix: %q %v %v", name, overwritten, err)
	}
	data, _ = os.ReadFile(path)
	var saved struct {
		Current  string
		Profiles []struct{ Name, Mode string }
	}
	if json.Unmarshal(data, &saved) != nil || len(saved.Profiles) != 4 || saved.Current != "role" || saved.Profiles[0].Mode != "External" || saved.Profiles[1].Name != "user" || saved.Profiles[2].Name != "role-2" || saved.Profiles[3].Name != "user-2" || !bytes.Contains(data, []byte("123456789123456789")) {
		t.Fatal("unexpected merge")
	}
	if err = os.WriteFile(path, []byte(`{"profiles":[{"name":"User","mode":"OAuth"},{"name":"user","mode":"OAuth"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if existingOAuthProfile(path, "user") != nil {
		t.Fatal("ambiguous name was offered for replacement")
	}
	if err = os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err = saveRAMProfile(path, "user", map[string]any{}, nil); err == nil {
		t.Fatal("expected error")
	}
	data, _ = os.ReadFile(path)
	if string(data) != "broken" {
		t.Fatal("wrote invalid config")
	}
}

func TestRAMOAuthProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX CLI integration")
	}
	entry, _ := url.Parse(testSSO)
	user := ramUser{CloudAccountExternalId: "123", CloudAccountUserId: "car_one", CloudAccountUserExternalId: "456"}
	for _, tc := range []struct {
		name, site, choice, auth, siteType, region, account, kind, uid string
		success                                                        bool
	}{
		{"ok", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "123", "RAMUser", "456", true},
		{"ok-intl", "global", "1", testAuthINTL, "INTL", "ap-southeast-1", "123", "RAMUser", "456", true},
		{"wrong-account", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "789", "RAMUser", "456", false},
		{"wrong-user", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "123", "RAMUser", "999", false},
		{"role", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "123", "AssumedRoleUser", "456", false},
		{"cancel", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "123", "RAMUser", "456", false},
		{"launch-error", "china_mainland", "0", testAuth, "CN", "cn-hangzhou", "123", "RAMUser", "456", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("ALIBABA_CLOUD_PROFILE", "unrelated")
			t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "secret-ak")
			t.Setenv("HTTPS_PROXY", "http://proxy.corp.local:8080")
			t.Setenv("SSL_CERT_FILE", "/tmp/corp-ca.pem")
			exe := filepath.Join(dir, "aliyun")
			script := `#!/bin/sh
set -eu
test -z "${ALIBABA_CLOUD_PROFILE:-}"
test -z "${ALIBABA_CLOUD_ACCESS_KEY_ID:-}"
test "${HTTPS_PROXY:-}" = "http://proxy.corp.local:8080"
test "${SSL_CERT_FILE:-}" = "/tmp/corp-ca.pem"
test "$HOME" = "$PWD" || test "$HOME" = "/private$PWD" || test "/private$HOME" = "$PWD"
if [ "$1" = version ]; then echo 3.3.10; exit 0; fi
if [ "$1" = configure ]; then
 read site
 test "$site" = ` + tc.choice + `
 echo '` + tc.auth + `'
 echo 'SignIn url: ` + tc.auth + `'
 read region
 test "$region" = ` + tc.region + `
 echo '{"profiles":[{"name":"default","mode":""},{"name":"idaas-ram-login","mode":"OAuth","oauth_site_type":"` + tc.siteType + `"}]}' > "$HOME/.aliyun/config.json"
else
 test "$1" = sts && test "$2" = GetCallerIdentity
 echo '{"AccountId":"` + tc.account + `","IdentityType":"` + tc.kind + `","UserId":"` + tc.uid + `"}'
fi
`
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			calls := 0
			caseUser := user
			caseUser.CloudAccountSite = tc.site
			p, err := authorizeRAM(ctx, exe, entry, false, tc.region, caseUser, func(link string) error {
				calls++
				if tc.name == "cancel" {
					cancel()
				}
				if tc.name == "launch-error" {
					return errors.New(tc.auth)
				}
				u, _ := url.Parse(link)
				if u.Query().Get("RelayState") != tc.auth {
					t.Error("missing relay")
				}
				return nil
			})
			if calls != 1 || (err == nil) != tc.success || (p != nil) != tc.success {
				t.Fatalf("opens=%d err=%v", calls, err)
			}
			if err != nil && strings.Contains(err.Error(), "synthetic") {
				t.Error("exposed authorization URL")
			}
			files, _ := os.ReadDir(dir)
			if len(files) != 1 {
				t.Error("temporary configuration retained")
			}
		})
	}
	if _, err := authorizeRAM(context.Background(), "/nonexistent/aliyun", entry, false, "cn-hangzhou", ramUser{CloudAccountSite: "unsupported"}, func(string) error { return nil }); err == nil {
		t.Fatal("accepted unsupported cloud account site")
	}
}

func TestRAMOAuthTermination(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("RAM OAuth requires macOS or Linux")
	}
	// Isolate the signal from the test runner, including when the handler regresses.
	if os.Getenv("IDAAS_TEST_RAM_TERMINATION") != "1" {
		dir := t.TempDir()
		exe := filepath.Join(dir, "aliyun")
		script := `#!/bin/sh
set -eu
if [ "$1" = version ]; then echo 3.3.10; exit 0; fi
read site
echo '{}' > "$HOME/.aliyun/config.json"
kill -TERM "$PPID"
exec /bin/sleep 10
`
		if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestRAMOAuthTermination$")
		cmd.Env = append(os.Environ(), "IDAAS_TEST_RAM_TERMINATION=1", "TMPDIR="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("termination helper: %v: %s", err, out)
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 1 || files[0].Name() != "aliyun" {
			t.Fatalf("temporary configuration retained: %v %v", files, err)
		}
		return
	}
	parent, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ctx, stop := ramAuthorizationContext(parent)
	defer stop()
	entry, _ := url.Parse(testSSO)
	profile, err := authorizeRAM(ctx, filepath.Join(os.TempDir(), "aliyun"), entry, false, "cn-hangzhou", ramUser{}, func(string) error {
		return errors.New("unexpected browser launch")
	})
	if !errors.Is(err, context.Canceled) || profile != nil {
		t.Fatalf("expected cancellation without a profile, got %v", err)
	}
}

func TestRAMOptions(t *testing.T) {
	for _, o := range []onboardOptions{{identityType: "unknown"}, {identityType: "role", separateSSO: true}, {identityType: "cloud-user", target: "aws-cli"}, {identityType: "cloud-user", target: "none"}, {identityType: "cloud-user", awsRegion: "us-west-2"}} {
		if validateIdentityOptions(&o) == nil {
			t.Fatalf("accepted %+v", o)
		}
	}
}

func TestRAMOnboardWriteFailureRecordsFailedTarget(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX CLI integration")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	for _, browser := range []string{"xdg-open", "open"} {
		if err := os.WriteFile(filepath.Join(home, browser), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(home, "aliyun")
	script := `#!/bin/sh
set -eu
if [ "$1" = version ]; then echo 3.3.10; exit 0; fi
if [ "$1" = configure ]; then
 read site
 echo '` + testAuth + `'
 read region
 echo '{"profiles":[{"name":"default","mode":""},{"name":"idaas-ram-login","mode":"OAuth","oauth_site_type":"CN"}]}' > "$HOME/.aliyun/config.json"
else
 echo '{"AccountId":"123","IdentityType":"RAMUser","UserId":"456"}'
fi
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".aliyun"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".aliyun", "config.json"), []byte("invalid-json"), 0600); err != nil {
		t.Fatal(err)
	}
	original := os.Stdin
	defer func() { os.Stdin = original }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString("1\n")
	w.Close()
	os.Stdin = r
	result := &onboardResult{SchemaVersion: 1, Status: "failed", Targets: []targetResult{}}
	users := []ramUser{{CloudAccountVendorType: vendorAlibaba, CloudAccountSite: "china_mainland", CloudAccountExternalId: "123", CloudAccountUserId: "car_one", CloudAccountUserExternalId: "456", CloudAccountUserName: "alice", SSOLoginURL: testSSO}}
	err = onboardRAMUser(&onboardOptions{identityType: "cloud-user"}, "tenant.example", "isolated-test", "https://eiam-developerapi.cn-hangzhou.aliyuncs.com", "https://tenant.example/oauth", users, result)
	r.Close()
	if err == nil {
		t.Fatal("expected write failure")
	}
	if result.Stage != "write_targets" || len(result.Targets) != 1 || result.Targets[0].Target != "aliyun-cli" || result.Targets[0].Status != "failed" || result.Targets[0].ErrorCode != "configuration_write_failed" {
		t.Fatalf("unexpected result targets: %+v", result)
	}
}

// Runs against the same isolated TLS endpoint and device cache as the role test.
func testRAMOnboard(t *testing.T, home, endpoint, broker, aliFile string) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("desktop browser")
	}
	t.Setenv("PATH", home)
	for _, browser := range []string{"xdg-open", "open"} {
		if err := os.WriteFile(filepath.Join(home, browser), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(home, "aliyun")
	script := `#!/bin/sh
set -eu
if [ "$1" = version ]; then echo 3.3.10; exit 0; fi
if [ "$1" = configure ]; then
 read site
 echo '` + testAuth + `'
 read region
 echo '{"profiles":[{"name":"default","mode":""},{"name":"idaas-ram-login","mode":"OAuth","oauth_site_type":"CN"}]}' > "$HOME/.aliyun/config.json"
else
 echo '{"AccountId":"123","IdentityType":"RAMUser","UserId":"456"}'
fi
`
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(broker)
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdin
	defer func() { os.Stdin = original }()
	for i, identity := range []string{"cloud-user", "cloud-user", "ram-user", "cloud-user", "cloud-user", "cloud-user"} {
		previous, err := os.ReadFile(aliFile)
		if err != nil {
			t.Fatal(err)
		}
		input, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdin = input
		w.WriteString([]string{"1\n", "1\n\n\n", "1\n\n", "1\ny\n", "1\nq\n", "1\n"}[i])
		w.Close()
		app := &cli.App{Commands: []*cli.Command{BuildCommand()}}
		args := []string{"idaas", "onboard", "--instance", strings.TrimPrefix(endpoint, "https://"), "--client-id", "iap_cloud_idaas_cli", "--config", broker, "--identity-type", identity}
		if i == 1 {
			args = append(args, "--target", "aliyun-cli", "--separate-sso")
		}
		err = app.Run(args)
		input.Close()
		if i >= 4 {
			current, readErr := os.ReadFile(aliFile)
			if err == nil || !strings.Contains(err.Error(), "confirmation cancelled") || readErr != nil || !bytes.Equal(previous, current) {
				t.Fatalf("cancelled confirmation must leave profiles unchanged: %v, %v", err, readErr)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	after, _ := os.ReadFile(broker)
	data, _ := os.ReadFile(aliFile)
	var saved struct {
		Current  string
		Profiles []struct{ Name, Mode string }
	}
	if !bytes.Equal(before, after) || json.Unmarshal(data, &saved) != nil || len(saved.Profiles) != 4 || saved.Profiles[3].Name != saved.Profiles[1].Name+"-3" || saved.Current != "original" || saved.Profiles[1].Mode != "OAuth" || saved.Profiles[2].Name != saved.Profiles[1].Name+"-2" {
		t.Fatal("RAM user onboard did not preserve existing profiles")
	}
}
