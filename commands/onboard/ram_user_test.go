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
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v2"
)

const testSSO = "https://tenant.example/login/app/app_123/saml2/sso"
const testAuth = "https://signin.aliyun.com/oauth2/v1/auth?response_type=code&client_id=4038181954557748008&redirect_uri=http%3A%2F%2F127.0.0.1%3A12345%2Fcli%2Fcallback&state=synthetic&code_challenge=sample&code_challenge_method=S256"

func TestRAMSelection(t *testing.T) {
	users := []ramUser{{CloudAccountVendorType: "aws"}, {CloudAccountVendorType: vendorAlibaba, CloudAccountExternalId: "123", CloudAccountUserId: "car_one", CloudAccountUserExternalId: "456", CloudAccountUserName: "alice\nname"}, {CloudAccountVendorType: vendorAlibaba, CloudAccountExternalId: "123", CloudAccountUserId: "car_two", CloudAccountUserExternalId: "789", CloudAccountUserName: "bob"}}
	var out bytes.Buffer
	got, err := selectRAMUser(bufio.NewReader(strings.NewReader("2\n")), &out, users)
	if err != nil || got.CloudAccountUserId != "car_two" || got.CloudAccountUserExternalId != "789" || strings.Contains(out.String(), "alice\nname") {
		t.Fatalf("selection: %v %v", got, err)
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
	for _, bad := range []string{"http://tenant.example/login/app/app_123/saml2/sso", testSSO + "?RelayState=foo", testSSO + "#bad", strings.Replace(testSSO, "tenant", "wrong", 1), strings.Replace(testSSO, "tenant", "x@tenant", 1)} {
		if _, err = parseSSOEntry(bad, "tenant.example", ""); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for _, bad := range []string{testAuth + "&state=duplicate", strings.Replace(testAuth, "signin.", "other.", 1), strings.Replace(testAuth, "4038181954557748008", "1", 1), strings.Replace(testAuth, "127.0.0.1", "host", 1)} {
		if _, err = ramBrowserURL(entry, bad, false); err == nil {
			t.Error("accepted invalid OAuth URL")
		}
	}
	target, err := ramBrowserURL(entry, testAuth, false)
	u, _ := url.Parse(target)
	if err != nil || u.Query().Get("RelayState") != testAuth || entry.String() != testSSO {
		t.Fatal("bad nested URL")
	}
	if target, err = ramBrowserURL(entry, testAuth, true); err != nil || target != testAuth {
		t.Fatal("bad separate flow")
	}
}

func TestRAMProfileMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	existing := []byte(`{"current":"role","extra":123456789123456789,"profiles":[{"name":"role","mode":"External"},{"name":"user","mode":"OAuth"}]}`)
	if err := os.WriteFile(path, existing, 0600); err != nil {
		t.Fatal(err)
	}
	name, err := saveRAMProfile(path, "user", map[string]any{"mode": "OAuth"})
	if err != nil || name != "user-2" {
		t.Fatal(name, err)
	}
	data, _ := os.ReadFile(path)
	var saved struct {
		Current  string
		Profiles []struct{ Name, Mode string }
	}
	if json.Unmarshal(data, &saved) != nil || len(saved.Profiles) != 3 || saved.Current != "role" || saved.Profiles[0].Mode != "External" || saved.Profiles[1].Name != "user" || saved.Profiles[2].Name != name || !bytes.Contains(data, []byte("123456789123456789")) {
		t.Fatal("unexpected merge")
	}
	if err = os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = saveRAMProfile(path, "user", map[string]any{}); err == nil {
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
		name, account, kind, uid string
		success                  bool
	}{
		{"ok", "123", "RAMUser", "456", true}, {"wrong-account", "789", "RAMUser", "456", false}, {"wrong-user", "123", "RAMUser", "999", false}, {"role", "123", "AssumedRoleUser", "456", false}, {"cancel", "123", "RAMUser", "456", false}, {"launch-error", "123", "RAMUser", "456", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("ALIBABA_CLOUD_PROFILE", "unrelated")
			exe := filepath.Join(dir, "aliyun")
			script := `#!/bin/sh
set -eu
test -z "${ALIBABA_CLOUD_PROFILE:-}"
test "$HOME" = "$PWD" || test "$HOME" = "/private$PWD" || test "/private$HOME" = "$PWD"
if [ "$1" = configure ]; then
 read site
 test "$site" = 0
 echo '` + testAuth + `'
 echo 'SignIn url: ` + testAuth + `'
 read region
 test "$region" = cn-hangzhou
 echo '{"profiles":[{"name":"default","mode":""},{"name":"idaas-ram-login","mode":"OAuth","oauth_site_type":"CN"}]}' > "$HOME/.aliyun/config.json"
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
			p, err := authorizeRAM(ctx, exe, entry, false, "cn-hangzhou", user, func(link string) error {
				calls++
				if tc.name == "cancel" {
					cancel()
				}
				if tc.name == "launch-error" {
					return errors.New(testAuth)
				}
				u, _ := url.Parse(link)
				if u.Query().Get("RelayState") != testAuth {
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
}

func TestRAMOptions(t *testing.T) {
	for _, o := range []onboardOptions{{identityType: "unknown"}, {identityType: "role", separateSSO: true}, {identityType: "cloud-user", target: "aws-cli"}, {identityType: "cloud-user", target: "none"}, {identityType: "cloud-user", awsRegion: "us-west-2"}} {
		if validateIdentityOptions(&o) == nil {
			t.Fatalf("accepted %+v", o)
		}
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
	for i, identity := range []string{"cloud-user", "cloud-user", "ram-user"} {
		input, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdin = input
		w.WriteString("1\n\n")
		w.Close()
		app := &cli.App{Commands: []*cli.Command{BuildCommand()}}
		args := []string{"idaas", "onboard", "--instance", strings.TrimPrefix(endpoint, "https://"), "--client-id", "iap_cloud_idaas_cli", "--config", broker, "--identity-type", identity}
		if i == 1 {
			args = append(args, "--target", "aliyun-cli", "--separate-sso")
		}
		err = app.Run(args)
		input.Close()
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
