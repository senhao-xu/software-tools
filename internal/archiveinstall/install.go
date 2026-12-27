// Package archiveinstall installs pinned binary distributions independently of apt.
package archiveinstall

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"go/version"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	xexec "xsh/internal/exec"
	"xsh/internal/log"
)

type Tool struct {
	Name, Label    string
	url, digest    string
	home, variable string
}

var Java = Tool{
	Name: "java", Label: "Oracle JDK 8u511 (linux/amd64)",
	url:    "https://github.com/senhao-xu/software-tools/releases/download/jdk-linux/jdk-8u511-linux-x64.tar.gz",
	digest: "d3e550d728e88a3a99b88c15bb14162eefa4db5758234a78efff317ecd47757b",
	home:   "/usr/lib/java/jdk1.8.0_511", variable: "JAVA_HOME",
}

var Maven = Tool{
	Name: "maven", Label: "Apache Maven 3.9.16",
	url:    "https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.16/apache-maven-3.9.16-bin.tar.gz",
	digest: "80ffca22aed9e8b9713a232f3394fd81d7f20322df75efdb2b047dbd3e3a23bb",
	home:   "/opt/apache-maven-3.9.16", variable: "MAVEN_HOME",
}

const GoVersion = "1.27.5"

var Go = goTool(runtime.GOARCH)

func goTool(arch string) Tool {
	digests := map[string]string{
		"amd64": "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91",
		"arm64": "6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb",
	}
	return Tool{
		Name: "go", Label: "Go " + GoVersion,
		url:    "https://go.dev/dl/go" + GoVersion + ".linux-" + arch + ".tar.gz",
		digest: digests[arch],
		home:   "/opt/go", variable: "GOROOT",
	}
}

var errOlderGo = errors.New("older Go toolchain")

func (t Tool) Install() error {
	return t.install("/", xexec.Download)
}

func (t Tool) install(root string, download func(string, string) error) error {
	if t.Name == Java.Name && (runtime.GOOS != "linux" || runtime.GOARCH != "amd64") {
		return fmt.Errorf("%s requires linux/amd64, got %s/%s", t.Label, runtime.GOOS, runtime.GOARCH)
	}
	if t.Name == Go.Name && (runtime.GOOS != "linux" || t.digest == "") {
		return fmt.Errorf("%s requires linux/amd64 or linux/arm64, got %s/%s", t.Label, runtime.GOOS, runtime.GOARCH)
	}
	home := filepath.Join(root, t.home)
	profile := filepath.Join(root, "etc/profile.d/xsh-"+t.Name+".sh")
	if t.Name == Maven.Name && !hasJava(root) {
		return fmt.Errorf("Maven requires Java 8+. Install both with 'xsh install java maven'")
	}
	content := profileContent(t.variable, home)
	exists, err := checkProfile(profile, content)
	if err != nil {
		return err
	}

	info, err := os.Lstat(home)
	switch {
	case os.IsNotExist(err):
		if err := t.unpack(home, download, false); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("refusing to replace %s", home)
	default:
		err := t.verify(home)
		switch {
		case errors.Is(err, errOlderGo):
			if err := t.unpack(home, download, true); err != nil {
				return err
			}
		case err != nil:
			return fmt.Errorf("leaving existing directory %s unchanged: %w", home, err)
		default:
			log.Info("%s already installed at %s", t.Label, home)
		}
	}

	if !exists {
		if err := writeProfile(profile, content); err != nil {
			return err
		}
	}
	log.Info("%s=%s. To activate in this shell, run: . %s", t.variable, home, profile)
	return nil
}

// Stage on the target filesystem so a failed download, extraction or version
// check cannot leave a partial installation in the final directory.
func (t Tool) unpack(home string, download func(string, string) error, upgrade bool) error {
	parent := filepath.Dir(home)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".xsh-"+t.Name+"-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	archive := filepath.Join(stage, filepath.Base(t.url))
	if err := download(t.url, archive); err != nil {
		return err
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", hash.Sum(nil)); got != t.digest {
		return fmt.Errorf("%s SHA-256 mismatch: got %s, expected %s", t.Name, got, t.digest)
	}
	if err := xexec.Run("tar", "--no-same-owner", "-xzf", archive, "-C", stage); err != nil {
		return err
	}
	dir := filepath.Join(stage, filepath.Base(home))
	if err := t.verify(dir); err != nil {
		return err
	}
	if upgrade {
		// Preserve the old tree outside stage, including on a failed rollback.
		backup := home + ".backup-" + strings.TrimPrefix(filepath.Base(stage), ".xsh-go-")
		if err := os.Rename(home, backup); err != nil {
			return err
		}
		if err := os.Rename(dir, home); err != nil {
			if restoreErr := os.Rename(backup, home); restoreErr != nil {
				return fmt.Errorf("install: %w; restore from %s: %v", err, backup, restoreErr)
			}
			return err
		}
		log.Info("previous Go installation saved at %s", backup)
		return nil
	}
	return os.Rename(dir, home)
}

// The profile installed earlier in the same invocation isn't in PATH yet.
func hasJava(root string) bool {
	if _, err := exec.LookPath("java"); err == nil {
		return true
	}
	for _, home := range []string{os.Getenv("JAVA_HOME"), filepath.Join(root, Java.home)} {
		if home != "" {
			if _, err := exec.LookPath(filepath.Join(home, "bin/java")); err == nil {
				return true
			}
		}
	}
	return false
}

// Inspect version metadata without executing an existing installation as root.
func (t Tool) verify(dir string) error {
	var files []string
	switch t.Name {
	case Maven.Name:
		files = []string{"bin/mvn", "lib/maven-core-3.9.16.jar"}
	case Java.Name:
		files = []string{"bin/java", "bin/javac", "jre/lib/amd64/server/libjvm.so", "release"}
	case Go.Name:
		files = []string{"bin/go", "bin/gofmt", "pkg/tool/linux_" + runtime.GOARCH + "/compile", "VERSION"}
	default:
		return fmt.Errorf("unknown archive %q", t.Name)
	}
	for _, name := range files {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 || (strings.HasPrefix(name, "bin/") && info.Mode()&0111 == 0) {
			return fmt.Errorf("invalid installation file %s", path)
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && (int(stat.Uid) != os.Geteuid() || info.Mode()&0022 != 0) {
			return fmt.Errorf("unsafe ownership or permissions on %s; check before adding to the system profile", path)
		}
	}
	if t.Name == Go.Name {
		data, err := os.ReadFile(filepath.Join(dir, "VERSION"))
		if err != nil {
			return err
		}
		got, _, _ := strings.Cut(string(data), "\n")
		want := "go" + GoVersion
		if version.IsValid(got) && version.Compare(got, want) < 0 {
			return fmt.Errorf("%w: %s", errOlderGo, got)
		}
		if got != want {
			return fmt.Errorf("expected %s in %s, got %q", want, dir, got)
		}
	}
	if t.Name == Java.Name {
		release, err := os.ReadFile(filepath.Join(dir, "release"))
		if err != nil {
			return err
		}
		if !strings.Contains(string(release), `JAVA_VERSION="1.8.0_511"`) {
			return fmt.Errorf("expected JDK 8u511 in %s", dir)
		}
	}
	return nil
}

func profileContent(variable, home string) string {
	content := fmt.Sprintf("# Managed by xsh\nexport %s=\"%s\"\n", variable, home)
	if variable == "GOROOT" {
		// Expand HOME at login, never while installing under sudo.
		content += "export GOPATH=\"$HOME/go\"\n" + prependBin("GOPATH")
	}
	return content + prependBin(variable)
}

func prependBin(variable string) string {
	return fmt.Sprintf(`case ":${PATH:-}:" in
    *":$%[1]s/bin:"*) ;;
    *) export PATH="$%[1]s/bin${PATH:+:$PATH}" ;;
esac
`, variable)
}

func checkProfile(path, content string) (bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().IsRegular() && info.Size() == int64(len(content)) {
		current, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		if string(current) == content {
			return true, nil
		}
	}
	return false, fmt.Errorf("refusing to overwrite different profile %s", path)
}

// Publish the complete profile without replacing a file created concurrently.
func writeProfile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".xsh-profile-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.WriteString(content); err == nil {
		err = f.Chmod(0644)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}
