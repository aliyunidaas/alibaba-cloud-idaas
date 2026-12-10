package install_cloud_cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/urfave/cli/v2"
)

type tool struct {
	name, executable, versionArg, guide string
}

var tools = []tool{
	{"aliyun-cli", "aliyun", "version", "https://help.aliyun.com/zh/cli/install-update-alibaba-cloud-cli"},
	{"aws-cli", "aws", "--version", "https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html"},
	{"tencentcloud-cli", "tccli", "--version", "https://cloud.tencent.com/document/product/440/34011"},
}

func BuildCommand() *cli.Command {
	return &cli.Command{
		Name:        "install-cloud-cli",
		Usage:       "Install selected cloud CLIs from official sources, or reuse compatible local versions",
		UsageText:   "alibaba-cloud-idaas install-cloud-cli [--check | --upgrade] <aliyun-cli|aws-cli|tencentcloud-cli> [more tools...]",
		Description: "Checks the selected tools before downloading. AWS requires CLI v2, Alibaba Cloud CLI requires v3 with External credentials, and TCCLI requires v3 or newer. Installing TCCLI requires Python 3 with venv and pip. On Windows, the official AWS CLI installer adds its installation directory to the user's PATH. No IDaaS login is required.",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "check", Usage: "Run local version and help probes without downloading, installing, or writing credential profiles"},
			&cli.BoolFlag{Name: "upgrade", Usage: "Allow installation of a compatible copy when an existing command is incompatible or unusable"},
		},
		Action: func(c *cli.Context) error {
			checkOnly, upgrade := c.Bool("check"), c.Bool("upgrade")
			if checkOnly && upgrade {
				return fmt.Errorf("--check and --upgrade cannot be used together")
			}
			selected, err := selectTools(c.Args().Slice())
			if err != nil {
				return err
			}
			return installSelected(selected, func(t tool) error {
				return ensureTool(c.Context, c.App.Writer, t, checkOnly, upgrade, knownPaths)
			})
		},
	}
}

func selectTools(names []string) ([]tool, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("select at least one cloud CLI: aliyun-cli, aws-cli, or tencentcloud-cli")
	}
	var selected []tool
	for _, name := range names {
		i := slices.IndexFunc(tools, func(t tool) bool { return t.name == name })
		if i < 0 {
			return nil, fmt.Errorf("unknown cloud CLI %q; select aliyun-cli, aws-cli, or tencentcloud-cli", name)
		}
		if !slices.Contains(selected, tools[i]) {
			selected = append(selected, tools[i])
		}
	}
	return selected, nil
}

func installSelected(selected []tool, ensure func(tool) error) error {
	var failures []error
	for _, t := range selected {
		if err := ensure(t); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w\n  Manual installation: %s", t.name, err, t.guide))
		}
	}
	return errors.Join(failures...)
}

func ensureTool(ctx context.Context, output io.Writer, t tool, checkOnly, upgrade bool, findKnownPaths func(tool, string) []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(home) {
		return fmt.Errorf("user home is not an absolute path: %s", home)
	}
	root := filepath.Join(home, ".cloud_idaas", "cloud-cli", "tools", runtime.GOOS+"-"+runtime.GOARCH, t.name)
	candidates := pathCandidates(t.executable)
	var problems []error
	if data, err := os.ReadFile(filepath.Join(root, "current")); err == nil {
		generation := string(data)
		if !strings.HasPrefix(generation, "install-") || filepath.Base(generation) != generation {
			problems = append(problems, fmt.Errorf("invalid installation record in %s", root))
		} else {
			candidates = append(candidates, installedPath(t, filepath.Join(root, generation)))
		}
	} else if !os.IsNotExist(err) {
		problems = append(problems, fmt.Errorf("read installation record: %w", err))
	}
	candidates = append(candidates, findKnownPaths(t, home)...)
	seen := make(map[string]bool)
	for _, path := range candidates {
		if seen[path] {
			continue
		}
		seen[path] = true
		if info, err := os.Lstat(path); os.IsNotExist(err) || (err == nil && info.IsDir()) {
			continue
		}
		version, err := probe(ctx, t, path)
		if err == nil {
			reportTool(output, "Reusing", t, path, version)
			return nil
		}
		problems = append(problems, fmt.Errorf("%s: %w", path, err))
	}
	if len(problems) > 0 && !upgrade {
		return fmt.Errorf("%w\n  To authorize installation of a compatible version, rerun install-cloud-cli --upgrade %s", errors.Join(problems...), t.name)
	}
	if checkOnly {
		return fmt.Errorf("no local executable found")
	}
	plan, err := planInstallation(t.name, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "Installing %s (%s/%s) ...\n", t.name, runtime.GOOS, runtime.GOARCH)
	if plan.method == "aws-msi" {
		fmt.Fprintln(output, "  The official AWS CLI MSI adds the installation directory to your user PATH.")
	}
	path, version, err := installTool(ctx, t, plan, root)
	if err != nil {
		return err
	}
	reportTool(output, "Installed", t, path, version)
	return nil
}

func pathCandidates(executable string) []string {
	suffixes := []string{""}
	if runtime.GOOS == "windows" {
		if extensions := os.Getenv("PATHEXT"); extensions != "" {
			suffixes = strings.Split(strings.ToLower(extensions), ";")
		} else {
			suffixes = []string{".com", ".exe", ".bat", ".cmd"}
		}
	}
	var candidates []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		dir, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		for _, suffix := range suffixes {
			if runtime.GOOS == "windows" {
				if suffix == "" || strings.ContainsAny(suffix, `/\:`) {
					continue
				}
				if !strings.HasPrefix(suffix, ".") {
					suffix = "." + suffix
				}
			}
			candidates = append(candidates, filepath.Join(dir, executable+suffix))
		}
	}
	return candidates
}

func reportTool(output io.Writer, action string, t tool, path, version string) {
	fmt.Fprintf(output, "%s %s %s at %s\n", action, t.name, version, path)
	if lookup, err := exec.LookPath(t.executable); err != nil || !sameExecutable(path, lookup) {
		fmt.Fprintf(output, "  Use this absolute path, or put %s ahead of other copies on PATH.\n", filepath.Dir(path))
	}
}

func sameExecutable(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

var versionNumber = regexp.MustCompile(`^v?([0-9]+)\.[0-9]+\.[0-9]+(?:\.[0-9]+)*(?:[-+][[:alnum:].+-]+)?$`)
var externalMode = regexp.MustCompile(`(?m)[|{][ \t]*External(?:[|} \t\r]|$)`)

func probe(ctx context.Context, t tool, path string) (string, error) {
	var env []string
	if t.name == "aliyun-cli" {
		// Version and help probes should not schedule update checks or telemetry.
		env = append(os.Environ(),
			"ALIBABA_CLOUD_CLI_NO_UPDATE_NOTIFIER=1",
			"ALIBABA_CLOUD_CLI_TELEMETRY_DISABLE=1",
			"ALIBABA_CLOUD_CLI_TELEMETRY_LOG_DISABLE=1",
		)
	}
	out, err := run(ctx, 30*time.Second, env, path, t.versionArg)
	if err != nil {
		return "", fmt.Errorf("cannot run version check: %w", err)
	}
	if out == "" {
		return "", fmt.Errorf("empty version output")
	}
	version, major := parseVersion(t, out)
	if major == "" {
		return "", fmt.Errorf("unrecognized version output")
	}
	switch t.name {
	case "aws-cli":
		if major != "2" {
			return "", fmt.Errorf("found AWS CLI %s; AWS CLI v2 is required", version)
		}
	case "aliyun-cli":
		help, err := run(ctx, 30*time.Second, env, path, "configure", "--help")
		if err != nil {
			return "", fmt.Errorf("cannot check External credential support: %w", err)
		}
		if major != "3" || !externalMode.MatchString(help) {
			return "", fmt.Errorf("found Alibaba Cloud CLI %s; v3 with External credentials is required", version)
		}
	case "tencentcloud-cli":
		if major == "0" || major == "1" || major == "2" {
			return "", fmt.Errorf("found TCCLI %s; v3 or newer is required", version)
		}
	}
	return version, nil
}

func parseVersion(t tool, output string) (version, major string) {
	for line := range strings.Lines(output) {
		candidate := strings.TrimSpace(line)
		if t.name == "aws-cli" {
			prefix, _, _ := strings.Cut(candidate, " ")
			var ok bool
			candidate, ok = strings.CutPrefix(prefix, "aws-cli/")
			if !ok {
				continue
			}
		}
		if matches := versionNumber.FindStringSubmatch(candidate); matches != nil {
			return candidate, matches[1]
		}
	}
	return "", ""
}

func run(ctx context.Context, timeout time.Duration, env []string, executable string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	var output commandOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s: %w", filepath.Base(executable), ctx.Err())
	}
	message := strings.TrimSpace(output.String())
	if err != nil {
		if message != "" {
			if len(message) > commandOutputTailLimit {
				message = "...\n" + message[len(message)-commandOutputTailLimit:]
			}
			return "", fmt.Errorf("%s: %w: %s", filepath.Base(executable), err, message)
		}
		return "", fmt.Errorf("%s: %w", filepath.Base(executable), err)
	}
	return message, nil
}

const (
	commandOutputHeadLimit = 128 * 1024
	commandOutputTailLimit = 3000
)

// Keep initial version/help text and the final diagnostics without buffering
// everything a probe or installer writes. Both streams share the same writer.
type commandOutput struct {
	head, tail []byte
	omitted    bool
}

func (output *commandOutput) Write(p []byte) (int, error) {
	written := len(p)
	headSize := min(len(p), commandOutputHeadLimit-len(output.head))
	output.head = append(output.head, p[:headSize]...)
	p = p[headSize:]
	if len(p) >= commandOutputTailLimit {
		output.omitted = output.omitted || len(output.tail)+len(p) > commandOutputTailLimit
		output.tail = append(output.tail[:0], p[len(p)-commandOutputTailLimit:]...)
		return written, nil
	}
	if excess := len(output.tail) + len(p) - commandOutputTailLimit; excess > 0 {
		output.omitted = true
		copy(output.tail, output.tail[excess:])
		output.tail = output.tail[:len(output.tail)-excess]
	}
	output.tail = append(output.tail, p...)
	return written, nil
}

func (output *commandOutput) String() string {
	if output.omitted {
		return string(output.head) + "\n...\n" + string(output.tail)
	}
	return string(output.head) + string(output.tail)
}
