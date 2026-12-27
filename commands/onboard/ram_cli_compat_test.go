package onboard

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Opt-in compatibility check. Never navigate to the authorization URL.
func TestRAMOfficialCLIURL(t *testing.T) {
	if os.Getenv("IDAAS_TEST_ALIYUN_OAUTH") != "1" {
		t.Skip("set IDAAS_TEST_ALIYUN_OAUTH=1 with aliyun CLI 3.3.10 installed")
	}
	exe, err := exec.LookPath("aliyun")
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := url.Parse(testSSO)
	for _, site := range []string{"china_mainland", "global"} {
		t.Run(site, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			opened := 0
			_, err = authorizeRAM(ctx, exe, entry, false, "cn-hangzhou", ramUser{CloudAccountSite: site}, func(link string) error {
				opened++
				u, e := url.Parse(link)
				if e != nil || u.Host != entry.Host || u.Query().Get("RelayState") == "" {
					t.Error("expected an SSO link containing the official authorization request")
				}
				return errors.New("stop before browser")
			})
			if opened != 1 || err == nil {
				t.Fatalf("unexpected CLI output for %s, calls=%d, error=%v", site, opened, err)
			}
		})
	}
}
