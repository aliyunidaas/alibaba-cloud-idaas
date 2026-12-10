package install_cloud_cli

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type installPlan struct {
	method, url string
}

func planInstallation(name, osName, arch string) (installPlan, error) {
	const aliyun = "https://aliyuncli.alicdn.com/aliyun-cli-"
	const aws = "https://awscli.amazonaws.com/"
	if (arch == "amd64" || arch == "arm64") && (osName == "darwin" || osName == "linux" || (osName == "windows" && arch == "amd64")) {
		switch name {
		case "aliyun-cli":
			switch osName {
			case "darwin":
				return installPlan{"aliyun-tgz", aliyun + "macosx-latest-" + arch + ".tgz"}, nil
			case "linux":
				return installPlan{"aliyun-tgz", aliyun + "linux-latest-" + arch + ".tgz"}, nil
			case "windows":
				return installPlan{"aliyun-zip", aliyun + "windows-latest-amd64.zip"}, nil
			}
		case "aws-cli":
			switch osName {
			case "darwin":
				return installPlan{"aws-pkg", aws + "AWSCLIV2.pkg"}, nil
			case "linux":
				linuxArch := "x86_64"
				if arch == "arm64" {
					linuxArch = "aarch64"
				}
				return installPlan{"aws-zip", aws + "awscli-exe-linux-" + linuxArch + ".zip"}, nil
			case "windows":
				return installPlan{"aws-msi", aws + "AWSCLIV2-User.msi"}, nil
			}
		case "tencentcloud-cli":
			return installPlan{method: "tccli-venv"}, nil
		}
	}
	return installPlan{}, fmt.Errorf("automatic installation for %s is unavailable on %s/%s", name, osName, arch)
}

func installedPath(t tool, dir string) string {
	switch t.name {
	case "aws-cli":
		if runtime.GOOS == "darwin" {
			return filepath.Join(dir, "aws-cli", "aws")
		}
		return filepath.Join(dir, "bin", "aws")
	case "tencentcloud-cli":
		if runtime.GOOS == "windows" {
			return filepath.Join(dir, "venv", "Scripts", "tccli.exe")
		}
		return filepath.Join(dir, "venv", "bin", "tccli")
	default:
		if runtime.GOOS == "windows" {
			return filepath.Join(dir, "aliyun.exe")
		}
		return filepath.Join(dir, "aliyun")
	}
}

func knownPaths(t tool, home string) []string {
	if runtime.GOOS != "windows" {
		paths := []string{filepath.Join(home, ".local", "bin", t.executable)}
		if t.name == "aws-cli" && runtime.GOOS == "darwin" {
			paths = append(paths, filepath.Join(home, "aws-cli", "aws"), "/usr/local/aws-cli/aws")
		}
		return paths
	}
	switch t.name {
	case "aws-cli":
		paths := awsWindowsPaths("LOCALAPPDATA", "Programs")
		for _, env := range []string{"ProgramW6432", "ProgramFiles"} {
			paths = append(paths, awsWindowsPaths(env)...)
		}
		return paths
	case "aliyun-cli":
		if local := os.Getenv("LOCALAPPDATA"); filepath.IsAbs(local) {
			return []string{filepath.Join(local, "AliyunCLI", "aliyun.exe")}
		}
	}
	return nil
}

func awsWindowsPaths(env string, components ...string) []string {
	if base := os.Getenv(env); filepath.IsAbs(base) {
		dir := filepath.Join(base, filepath.Join(components...))
		return []string{filepath.Join(dir, "Amazon", "AWSCLIV2", "aws.exe")}
	}
	return nil
}

const installerTimeout = 15 * time.Minute

func installTool(ctx context.Context, t tool, plan installPlan, root string) (path, version string, installErr error) {
	downloadDir, err := os.MkdirTemp("", "idaas-cloud-cli-")
	if err != nil {
		return "", "", fmt.Errorf("create temporary download directory: %w", err)
	}
	defer os.RemoveAll(downloadDir)
	var archive string
	if plan.url != "" {
		archive = filepath.Join(downloadDir, filepath.Base(plan.url))
		if err := download(ctx, plan.url, archive); err != nil {
			return "", "", fmt.Errorf("download %s: %w", plan.url, err)
		}
	}
	if plan.method == "aws-msi" {
		return installAWSWindows(ctx, t, archive)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", "", fmt.Errorf("create install directory: %w", err)
	}
	dir, err := os.MkdirTemp(root, "install-")
	if err != nil {
		return "", "", fmt.Errorf("create staged installation: %w", err)
	}
	defer func() {
		if installErr != nil {
			os.RemoveAll(dir)
		}
	}()
	path = installedPath(t, dir)
	switch plan.method {
	case "aliyun-tgz":
		err = extractAliyunTar(archive, path)
	case "aliyun-zip":
		err = extractZIP(archive, dir, "aliyun.exe", maxZIPExtraction)
	case "aws-pkg":
		err = installAWSMac(ctx, archive, dir, downloadDir)
	case "aws-zip":
		if err = extractZIP(archive, downloadDir, "", maxZIPExtraction); err == nil {
			_, err = run(ctx, installerTimeout, nil, filepath.Join(downloadDir, "aws", "install"),
				"--install-dir", filepath.Join(dir, "aws-cli"), "--bin-dir", filepath.Dir(path))
		}
	case "tccli-venv":
		err = installTCCLI(ctx, dir)
	}
	if err != nil {
		return "", "", fmt.Errorf("install %s: %w", t.name, err)
	}
	version, err = probe(ctx, t, path)
	if err != nil {
		return "", "", fmt.Errorf("verify %s: %w", path, err)
	}
	// The path must stay in place after verification: venv launchers and AWS links
	// can contain absolute paths. Publish only the completed installation.
	record := filepath.Join(dir, ".current")
	if err = os.WriteFile(record, []byte(filepath.Base(dir)), 0600); err == nil {
		err = os.Rename(record, filepath.Join(root, "current"))
	}
	if err != nil {
		return "", "", fmt.Errorf("record verified installation: %w", err)
	}
	return path, version, nil
}

func installAWSMac(ctx context.Context, archive, dir, downloadDir string) error {
	var location strings.Builder
	if err := xml.EscapeText(&location, []byte(dir)); err != nil {
		return err
	}
	choices := filepath.Join(downloadDir, "choices.xml")
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><array><dict>
<key>choiceAttribute</key><string>customLocation</string>
<key>attributeSetting</key><string>` + location.String() + `</string>
<key>choiceIdentifier</key><string>default</string>
</dict></array></plist>`
	if err := os.WriteFile(choices, []byte(plist), 0600); err != nil {
		return err
	}
	_, err := run(ctx, installerTimeout, nil, "/usr/sbin/installer", "-pkg", archive,
		"-target", "CurrentUserHomeDirectory", "-applyChoiceChangesXML", choices)
	return err
}

func installAWSWindows(ctx context.Context, t tool, archive string) (string, string, error) {
	systemRoot := os.Getenv("SystemRoot")
	if !filepath.IsAbs(systemRoot) {
		return "", "", fmt.Errorf("Windows SystemRoot is missing or invalid")
	}
	_, err := run(ctx, installerTimeout, nil, filepath.Join(systemRoot, "System32", "msiexec.exe"), "/i", archive, "/qn", "/norestart")
	var exit *exec.ExitError
	reboot := errors.As(err, &exit) && exit.ExitCode() == 3010
	if err != nil && !reboot {
		return "", "", err
	}
	paths := awsWindowsPaths("LOCALAPPDATA", "Programs")
	if len(paths) == 0 {
		return "", "", fmt.Errorf("cannot locate the current user's aws.exe: LOCALAPPDATA is missing or invalid")
	}
	var checks []error
	for _, path := range paths {
		version, err := probe(ctx, t, path)
		if err == nil {
			return path, version, nil
		}
		checks = append(checks, fmt.Errorf("%s: %w", path, err))
	}
	if reboot {
		return "", "", fmt.Errorf("AWS installer requires a restart (3010); restart Windows and retry")
	}
	return "", "", fmt.Errorf("AWS installer completed but could not verify the current user's aws.exe: %v", errors.Join(checks...))
}

func installTCCLI(ctx context.Context, dir string) error {
	names := []string{"python3"}
	if runtime.GOOS == "windows" {
		names = []string{"py", "python", "python3"}
	}
	return installTCCLIWithPythonCandidates(ctx, dir, names)
}

func installTCCLIWithPythonCandidates(ctx context.Context, dir string, names []string) error {
	venv := filepath.Join(dir, "venv")
	venvPython := filepath.Join(venv, "bin", "python")
	if runtime.GOOS == "windows" {
		venvPython = filepath.Join(venv, "Scripts", "python.exe")
	}
	env := officialPipEnv(os.Environ())
	var failures []error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		path, err := exec.LookPath(name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var args []string
		if name == "py" {
			args = append(args, "-3")
		}
		args = append(args, "-I", "-m", "venv", venv)
		_, err = run(ctx, time.Minute, nil, path, args...)
		if err == nil {
			_, err = run(ctx, installerTimeout, env, venvPython, "-I", "-m", "pip", "--isolated", "--no-input",
				"--disable-pip-version-check", "--timeout", "60", "install", "--index-url", "https://pypi.org/simple", "tccli")
			if err == nil {
				return nil
			}
			err = fmt.Errorf("install tccli from PyPI: %w", err)
		} else {
			err = fmt.Errorf("create venv: %w", err)
		}
		failures = append(failures, fmt.Errorf("%s: %w", path, err))
		if err := os.RemoveAll(venv); err != nil {
			return errors.Join(append(failures, fmt.Errorf("remove failed venv: %w", err))...)
		}
	}
	return fmt.Errorf("could not install TCCLI using Python 3 with venv and pip: %w", errors.Join(failures...))
}

func officialPipEnv(environ []string) []string {
	var env []string
	for _, entry := range environ {
		if !strings.HasPrefix(strings.ToUpper(entry), "PIP_") {
			env = append(env, entry)
		}
	}
	return append(env, "PIP_CONFIG_FILE="+os.DevNull)
}
