package install_cloud_cli

import (
	"archive/zip"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aliyunidaas/alibaba-cloud-idaas/constants"
	"github.com/aliyunidaas/alibaba-cloud-idaas/utils"
	"github.com/urfave/cli/v2"
)

func TestDownloadVerifiesTLSWithConfiguredCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/archive", http.StatusFound)
		case "/cross-host":
			http.Redirect(w, r, "https://localhost/archive", http.StatusFound)
		default:
			io.WriteString(w, "installer")
		}
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	oldCA, oldSkip := utils.RootCertificates, utils.UnsafeSkipCertificateVerification
	t.Cleanup(func() {
		utils.RootCertificates = oldCA
		utils.UnsafeSkipCertificateVerification = oldSkip
	})
	utils.RootCertificates = ""
	utils.UnsafeSkipCertificateVerification = true
	destination := filepath.Join(dir, "download")
	if err := download(t.Context(), server.URL+"/archive", destination); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("expected untrusted TLS certificate to fail even with opt-out enabled, error = %v", err)
	}
	utils.RootCertificates = filepath.Join(dir, "missing.pem")
	if err := download(t.Context(), server.URL+"/archive", destination); err == nil || !strings.Contains(err.Error(), constants.EnvRootCertificates) {
		t.Fatalf("expected an actionable error for the configured CA, error = %v", err)
	}
	utils.RootCertificates = caFile
	if err := download(t.Context(), server.URL+"/cross-host", destination); err == nil || !strings.Contains(err.Error(), "unexpected download redirect") {
		t.Fatalf("expected cross-host redirect to fail, error = %v", err)
	}
	if err := download(t.Context(), strings.Replace(server.URL, "https:", "http:", 1), destination); err == nil || !strings.Contains(err.Error(), "require HTTPS") {
		t.Fatalf("expected HTTP to fail, error = %v", err)
	}
	if err := download(t.Context(), server.URL+"/redirect", destination); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(destination); err != nil || string(contents) != "installer" {
		t.Fatalf("contents = %q, error = %v", contents, err)
	}
}

func TestSelectTools(t *testing.T) {
	selected, err := selectTools([]string{"tencentcloud-cli", "aws-cli", "aws-cli"})
	if err != nil || !slices.Equal(selected, []tool{tools[2], tools[1]}) {
		t.Fatalf("selected = %v, error = %v", selected, err)
	}
	for _, names := range [][]string{nil, {"aws-cli", "none"}, {"aliyun-cli,aws-cli"}} {
		if _, err := selectTools(names); err == nil {
			t.Fatalf("accepted invalid selection: %v", names)
		}
	}
}

func TestInstallPlan(t *testing.T) {
	cases := []struct{ name, os, arch, method, asset string }{
		{"aliyun-cli", "darwin", "arm64", "aliyun-tgz", "aliyun-cli-macosx-latest-arm64.tgz"},
		{"aliyun-cli", "linux", "amd64", "aliyun-tgz", "aliyun-cli-linux-latest-amd64.tgz"},
		{"aliyun-cli", "windows", "amd64", "aliyun-zip", "aliyun-cli-windows-latest-amd64.zip"},
		{"aws-cli", "darwin", "amd64", "aws-pkg", "AWSCLIV2.pkg"},
		{"aws-cli", "linux", "amd64", "aws-zip", "awscli-exe-linux-x86_64.zip"},
		{"aws-cli", "linux", "arm64", "aws-zip", "awscli-exe-linux-aarch64.zip"},
		{"aws-cli", "windows", "amd64", "aws-msi", "AWSCLIV2-User.msi"},
		{"tencentcloud-cli", "windows", "amd64", "tccli-venv", ""},
	}
	for _, tc := range cases {
		plan, err := planInstallation(tc.name, tc.os, tc.arch)
		if err != nil || plan.method != tc.method || !strings.HasSuffix(plan.url, tc.asset) {
			t.Errorf("%+v: plan = %+v, error = %v", tc, plan, err)
		}
	}
	if _, err := planInstallation("aws-cli", "windows", "386"); err == nil {
		t.Fatal("unexpected installation plan for 32-bit Windows")
	}
}

func TestParseVersionWithDiagnostics(t *testing.T) {
	cases := []struct {
		tool        tool
		output      string
		want, major string
	}{
		{tools[0], "3.6.1\n", "3.6.1", "3"},
		{tools[1], "diagnostic\naws-cli/2.27.41 Python/3.13", "2.27.41", "2"},
		{tools[2], "ssl warning\n3.1.217.1\n", "3.1.217.1", "3"},
		{tools[1], "aws version 2.0.1", "", ""},
	}
	for _, tc := range cases {
		version, major := parseVersion(tc.tool, tc.output)
		if version != tc.want || major != tc.major {
			t.Errorf("parseVersion(%q) = %q, %q; want %q, %q", tc.output, version, major, tc.want, tc.major)
		}
	}
}

func TestAliyunProbeDisablesBackgroundWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable fixture")
	}
	t.Setenv("ALIBABA_CLOUD_CLI_TELEMETRY_DISABLE", "0")
	path := filepath.Join(t.TempDir(), "aliyun")
	script := `#!/bin/sh
test "$ALIBABA_CLOUD_CLI_NO_UPDATE_NOTIFIER" = 1 || exit 1
test "$ALIBABA_CLOUD_CLI_TELEMETRY_DISABLE" = 1 || exit 1
test "$ALIBABA_CLOUD_CLI_TELEMETRY_LOG_DISABLE" = 1 || exit 1
case "$1" in
version) echo 3.6.1 ;;
configure) echo '--mode AK|StsToken| External  ' ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if version, err := probe(t.Context(), tools[0], path); err != nil || version != "3.6.1" {
		t.Fatalf("version = %q, error = %v", version, err)
	}
}

func TestExternalModeInHelp(t *testing.T) {
	for _, tc := range []struct {
		help string
		want bool
	}{
		{"aliyun configure --mode {AK|External|OIDC}", true},
		{"aliyun configure --mode {AK | External }", true},
		{"--mode AK|StsToken|External", true},
		{"--mode AK|StsToken|External\r\n  --profile NAME", true},
		{"--mode AK|External [--profile NAME]", true},
		{"--mode {AK|ExternalProcess|StsToken}", false},
		{"--mode {AK|External-Custom}", false},
		{"--mode {AK|StsToken}\nSee External credentials", false},
	} {
		if got := externalMode.MatchString(tc.help); got != tc.want {
			t.Errorf("externalMode.MatchString(%q) = %v, want %v", tc.help, got, tc.want)
		}
	}
}

func TestRunBoundsOutputAndRetainsDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX subprocess fixture")
	}
	path := filepath.Join(t.TempDir(), "noisy-output")
	noise := strings.Repeat("diagnostic line\n", commandOutputHeadLimit/8)
	if err := os.WriteFile(path, []byte(noise), 0600); err != nil {
		t.Fatal(err)
	}
	script := `printf 'aws-cli/2.27.41 Python/3.13\n'; /bin/cat "$1"; /bin/cat "$1" >&2; printf 'last diagnostic\n' >&2; exit "$2"`
	out, err := run(t.Context(), 10*time.Second, nil, "/bin/sh", "-c", script, "noisy-tool", path, "0")
	if err != nil {
		t.Fatal(err)
	}
	if version, _ := parseVersion(tools[1], out); version != "2.27.41" || !strings.HasSuffix(out, "last diagnostic") || len(out) > commandOutputHeadLimit+commandOutputTailLimit+len("\n...\n") {
		t.Fatalf("expected version and final diagnostics within limit, version = %q, output length = %d", version, len(out))
	}
	_, err = run(t.Context(), 10*time.Second, nil, "/bin/sh", "-c", script, "noisy-tool", path, "23")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("expected exit status 23, error = %v", err)
	}
	if message := err.Error(); !strings.HasSuffix(message, "last diagnostic") || strings.Contains(message, "aws-cli/2.27.41") || len(message) > commandOutputTailLimit+100 {
		t.Fatalf("expected only final diagnostics on failure, error length = %d", len(message))
	}
}

func TestReuseAndRequireUpgradeConsent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable fixture")
	}
	home := t.TempDir()
	bin := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	exe := filepath.Join(bin, "aws")
	trustedDir := t.TempDir()
	knownExe := filepath.Join(trustedDir, "aws")
	findKnownPaths := func(tool, string) []string { return []string{knownExe} }
	setVersion := func(path, version string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' 'aws-cli/"+version+" Python/3.13'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	setVersion(exe, "2.27.41")
	var out strings.Builder
	if err := ensureTool(t.Context(), &out, tools[1], false, false, findKnownPaths); err != nil || !strings.Contains(out.String(), "Reusing aws-cli 2.27.41") {
		t.Fatalf("output = %q, error = %v", out.String(), err)
	}
	out.Reset()
	if err := ensureTool(t.Context(), &out, tools[1], false, true, findKnownPaths); err != nil || !strings.HasPrefix(out.String(), "Reusing aws-cli 2.27.41") {
		t.Fatalf("compatible tool with --upgrade: output = %q, error = %v", out.String(), err)
	}
	setVersion(exe, "1.38.0")
	if err := ensureTool(t.Context(), io.Discard, tools[1], false, false, findKnownPaths); err == nil || !strings.Contains(err.Error(), "--upgrade aws-cli") {
		t.Fatalf("error = %v", err)
	}
	if err := os.Chmod(exe, 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureTool(t.Context(), io.Discard, tools[1], false, false, findKnownPaths); err == nil || !strings.Contains(err.Error(), "--upgrade aws-cli") || !strings.Contains(err.Error(), "cannot run version check") {
		t.Fatalf("non-executable PATH entry must require upgrade consent, error = %v", err)
	}
	if err := os.Chmod(exe, 0700); err != nil {
		t.Fatal(err)
	}
	setVersion(knownExe, "2.32.0")
	out.Reset()
	if err := ensureTool(t.Context(), &out, tools[1], false, false, findKnownPaths); err != nil || !strings.Contains(out.String(), "Reusing aws-cli 2.32.0 at "+knownExe) {
		t.Fatalf("expected to reuse compatible copy at a known location, output = %q, error = %v", out.String(), err)
	}
	secondBin := t.TempDir()
	secondExe := filepath.Join(secondBin, "aws")
	setVersion(secondExe, "2.28.0")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+secondBin)
	out.Reset()
	if err := ensureTool(t.Context(), &out, tools[1], false, false, findKnownPaths); err != nil || !strings.Contains(out.String(), "Reusing aws-cli 2.28.0 at "+secondExe) {
		t.Fatalf("expected to reuse later PATH entry, output = %q, error = %v", out.String(), err)
	}
	t.Setenv("PATH", bin)

	root := filepath.Join(home, ".cloud_idaas", "cloud-cli", "tools", runtime.GOOS+"-"+runtime.GOARCH, "aws-cli")
	path := installedPath(tools[1], filepath.Join(root, "install-fixture"))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	setVersion(path, "2.34.0")
	if err := os.WriteFile(filepath.Join(root, "current"), []byte("install-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := ensureTool(t.Context(), &out, tools[1], false, false, findKnownPaths); err != nil || !strings.Contains(out.String(), path) || !strings.Contains(out.String(), "ahead of other copies on PATH") {
		t.Fatalf("output = %q, error = %v", out.String(), err)
	}

	if err := os.WriteFile(filepath.Join(root, "current"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	setVersion(exe, "2.27.41")
	out.Reset()
	if err := ensureTool(t.Context(), &out, tools[1], false, false, findKnownPaths); err != nil || !strings.Contains(out.String(), "Reusing aws-cli 2.27.41") {
		t.Fatalf("output = %q, error = %v", out.String(), err)
	}
}

func TestCheckReportsManagedPathAndMissingTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable fixture")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	root := filepath.Join(home, ".cloud_idaas", "cloud-cli", "tools", runtime.GOOS+"-"+runtime.GOARCH)
	awsRoot := filepath.Join(root, "aws-cli")
	path := installedPath(tools[1], filepath.Join(awsRoot, "install-fixture"))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' 'aws-cli/2.27.41 Python/3.13'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(awsRoot, "current"), []byte("install-fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	app := &cli.App{Commands: []*cli.Command{BuildCommand()}, Writer: &out}
	err := app.RunContext(t.Context(), []string{"idaas", "install-cloud-cli", "--check", "tencentcloud-cli", "aws-cli"})
	if err == nil || !strings.Contains(err.Error(), "tencentcloud-cli: no local executable found") {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(out.String(), "Reusing aws-cli 2.27.41 at "+path) || strings.Contains(out.String(), "Installing") {
		t.Fatalf("output = %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "tencentcloud-cli")); !os.IsNotExist(err) {
		t.Fatalf("check wrote installation files, stat error = %v", err)
	}
	err = app.RunContext(t.Context(), []string{"idaas", "install-cloud-cli", "--check", "--upgrade", "aws-cli"})
	if err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("error = %v", err)
	}
	out.Reset()
	err = app.RunContext(t.Context(), []string{"idaas", "install-cloud-cli", "aws-cli", "tencentcloud-cli"})
	if err == nil || !strings.Contains(err.Error(), "Python 3 with venv and pip") || !strings.Contains(out.String(), "Reusing aws-cli 2.27.41 at "+path) {
		t.Fatalf("missing Python after AWS reuse: output = %q, error = %v", out.String(), err)
	}
	if record, err := os.ReadFile(filepath.Join(awsRoot, "current")); err != nil || string(record) != "install-fixture" {
		t.Fatalf("AWS record after TCCLI failure = %q, error = %v", record, err)
	}
}

func TestReuseFromRelativePATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable fixture")
	}
	workdir := t.TempDir()
	t.Chdir(workdir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "./bin")
	if err := os.Mkdir("bin", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bin/aws", []byte("#!/bin/sh\nprintf '%s\\n' 'aws-cli/2.27.41 Python/3.13'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, checkOnly := range []bool{true, false} {
		var out strings.Builder
		err := ensureTool(t.Context(), &out, tools[1], checkOnly, false, knownPaths)
		if err != nil || !strings.HasPrefix(out.String(), "Reusing aws-cli 2.27.41 at "+filepath.Join(workdir, "bin", "aws")+"\n") {
			t.Fatalf("checkOnly = %v, output = %q, error = %v", checkOnly, out.String(), err)
		}
	}
}

func TestTCCLIRetriesWithNextPythonAfterPipFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX fixtures for the shared interpreter fallback")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	first := `#!/bin/sh
for venv do :; done
/bin/mkdir -p "$venv/bin"
/bin/cat > "$venv/bin/python" <<'PYTHON'
#!/bin/sh
echo 'No module named pip' >&2
exit 1
PYTHON
/bin/chmod 700 "$venv/bin/python"
`
	second := `#!/bin/sh
for venv do :; done
[ ! -e "$venv" ] || exit 2
/bin/mkdir -p "$venv/bin"
/bin/cat > "$venv/bin/python" <<'PYTHON'
#!/bin/sh
exit 0
PYTHON
/bin/chmod 700 "$venv/bin/python"
`
	for name, script := range map[string]string{"py": first, "python": second} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	err := installTCCLIWithPythonCandidates(t.Context(), dir, []string{"py"})
	if err == nil || !strings.Contains(err.Error(), "No module named pip") {
		t.Fatalf("expected pip failure, error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "venv")); !os.IsNotExist(err) {
		t.Fatalf("expected failed venv to be removed, stat error = %v", err)
	}
	if err := installTCCLIWithPythonCandidates(t.Context(), dir, []string{"py", "python"}); err != nil {
		t.Fatalf("expected second Python candidate to succeed, error = %v", err)
	}
}

func TestInstallSelectedContinuesAfterFailure(t *testing.T) {
	var visited []string
	err := installSelected(tools, func(t tool) error {
		visited = append(visited, t.name)
		if t.name == "aws-cli" {
			return fmt.Errorf("installer unavailable")
		}
		return nil
	})
	if !slices.Equal(visited, []string{"aliyun-cli", "aws-cli", "tencentcloud-cli"}) {
		t.Fatalf("visited = %v", visited)
	}
	if err == nil || !strings.Contains(err.Error(), "aws-cli: installer unavailable") || !strings.Contains(err.Error(), tools[1].guide) {
		t.Fatalf("error = %v", err)
	}
}

func TestExtractZIPRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "vendor.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	if _, err := w.Create("../escaped"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractZIP(archive, filepath.Join(dir, "extract"), "", maxZIPExtraction); err == nil {
		t.Fatal("accepted archive entry outside the extraction directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("outside file status: %v", err)
	}
}

func TestExtractZIPEnforcesTotalBudget(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "vendor.zip")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for _, name := range []string{"first", "second"} {
		entry, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, "abc"); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractZIP(archive, filepath.Join(dir, "exact"), "", 6); err != nil {
		t.Fatalf("archive at the exact limit failed: %v", err)
	}
	over := filepath.Join(dir, "over")
	if err := extractZIP(archive, over, "", 5); err == nil || !strings.Contains(err.Error(), "second") {
		t.Fatalf("expected the second entry to exceed the total budget, error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(over, "second")); !os.IsNotExist(err) {
		t.Fatalf("entry over budget should not be written, stat error = %v", err)
	}
}

func TestWriteFileStopsAtLimit(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "file")
	written, err := writeFile(dest, 0600, strings.NewReader("abcd"), 3)
	if written != 3 || err == nil || !strings.Contains(err.Error(), "exceeds 3 bytes") {
		t.Fatalf("written = %d, error = %v", written, err)
	}
	if contents, err := os.ReadFile(dest); err != nil || string(contents) != "abc" {
		t.Fatalf("file contents = %q, error = %v", contents, err)
	}
}
