package onboard

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aliyunidaas/alibaba-cloud-idaas/commands/common"
)

const oauthTempName = "idaas-ram-login"

var officialCallback = regexp.MustCompile(`^http://127\.0\.0\.1:1234[5-9]/cli/callback$`)

// Only relay the original URL emitted by the official China CLI. The child
// retains the verifier, handles its own loopback callback and checks state.
func ramBrowserURL(entry *url.URL, auth string, separate bool) (string, error) {
	invalid := fmt.Errorf("unexpected official-cli OAuth authorization URL")
	u, err := url.Parse(auth)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host != "signin.aliyun.com" ||
		u.EscapedPath() != "/oauth2/v1/auth" || u.Fragment != "" {
		return "", invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 6 || q.Get("client_id") != "4038181954557748008" ||
		q.Get("response_type") != "code" || !officialCallback.MatchString(q.Get("redirect_uri")) ||
		q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("code_challenge") == "" {
		return "", invalid
	}
	for _, v := range q {
		if len(v) != 1 {
			return "", invalid
		}
	}
	if separate {
		return auth, nil
	}
	sso := *entry
	sso.RawQuery = url.Values{"RelayState": {auth}}.Encode()
	return sso.String(), nil
}

func authorizeRAM(ctx context.Context, exe string, entry *url.URL, separate bool, region string, user ramUser, open func(string) error) (map[string]any, error) {
	home, err := os.MkdirTemp("", "idaas-ram-oauth-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(home)
	dir := filepath.Join(home, ".aliyun")
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "config.json")
	// Resolve aliyun in the parent. The child gets no ambient credential
	// providers or browser launchers. Only the parent opens the chosen URL.
	command := func(ctx context.Context, args ...string) *exec.Cmd {
		args = append(args, "--profile", oauthTempName, "--config-path", file)
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + home, "LANG=en_US.UTF-8"}
		return cmd
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := command(child, "configure", "--mode", "OAuth")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start aliyun configure: %w", err)
	}
	// configure reads the site and region using independent buffered scanners.
	// Send the latter only after the site prompt has been consumed.
	_, err = fmt.Fprintln(stdin, "0")
	scanner := bufio.NewScanner(stdout)
	opened := false
	for err == nil && scanner.Scan() {
		if opened {
			continue
		}
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "https://") {
			continue
		}
		var target string
		target, err = ramBrowserURL(entry, line, separate)
		if err != nil {
			break
		}
		if open(target) != nil {
			err = fmt.Errorf("cannot open the browser for RAM authorization")
			break
		}
		opened = true
		_, err = fmt.Fprintln(stdin, region)
		stdin.Close()
	}
	if err != nil || scanner.Err() != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("RAM authorization cancelled or timed out; check official-cli access or retry with --separate-sso: %w", ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	if !opened || waitErr != nil || scanner.Err() != nil {
		return nil, fmt.Errorf("OAuth failed; check Alibaba Cloud CLI compatibility (3.3.10), official-cli assignment and --separate-sso")
	}
	check, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	output, err := command(check, "sts", "GetCallerIdentity", "--region", region, "--mode", "OAuth").Output()
	if err != nil {
		return nil, fmt.Errorf("cannot verify OAuth identity using GetCallerIdentity")
	}
	var caller struct{ AccountId, IdentityType, UserId string }
	if json.Unmarshal(output, &caller) != nil || caller.IdentityType != "RAMUser" ||
		caller.AccountId != user.CloudAccountExternalId || caller.UserId != user.CloudAccountUserExternalId {
		return nil, fmt.Errorf("OAuth identity does not match the selected RAM user; check the browser account and retry in the same browser session")
	}
	return readVerifiedProfile(file, region)
}

// Fresh CLI configs can contain an extra, empty default profile.
func readVerifiedProfile(file, region string) (map[string]any, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("cannot read verified OAuth profile")
	}
	root, err := common.DecodeConfigObject(data)
	if err != nil {
		return nil, fmt.Errorf("invalid OAuth configuration")
	}
	profiles, _ := root["profiles"].([]any)
	var selected map[string]any
	for _, item := range profiles {
		p, _ := item.(map[string]any)
		if p["name"] != oauthTempName {
			continue
		}
		if selected != nil || p["mode"] != "OAuth" || p["oauth_site_type"] != "CN" {
			return nil, fmt.Errorf("invalid or ambiguous official-cli OAuth profile")
		}
		selected = p
	}
	if selected == nil {
		return nil, fmt.Errorf("missing official-cli OAuth profile")
	}
	selected["region_id"] = region
	return selected, nil
}
