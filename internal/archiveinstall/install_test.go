package archiveinstall

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func testArchive(t *testing.T, tool Tool, files map[string]string) (Tool, func(string, string) error) {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{Name: filepath.Join(filepath.Base(tool.home), name), Mode: 0755, Size: int64(len(content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tool.digest = fmt.Sprintf("%x", sha256.Sum256(b.Bytes()))
	return tool, func(url, dst string) error {
		if url != tool.url {
			t.Fatalf("unexpected download %s", url)
		}
		return os.WriteFile(dst, b.Bytes(), 0600)
	}
}

func noDownload(url, dst string) error {
	return fmt.Errorf("unexpected download of %s", url)
}

func TestInstallArchives(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("Linux x64 JDK")
	}
	root := t.TempDir()
	t.Setenv("JAVA_HOME", "")
	t.Setenv("PATH", "/usr/bin:/bin")
	jdk, download := testArchive(t, Java, map[string]string{
		"bin/java": "java", "bin/javac": "javac", "jre/lib/amd64/server/libjvm.so": "vm",
		"release": "JAVA_VERSION=\"1.8.0_511\"\n",
	})
	if err := jdk.install(root, download, Default); err != nil {
		t.Fatal(err)
	}
	maven, download := testArchive(t, Maven, map[string]string{
		"bin/mvn": "mvn", "lib/maven-core-3.9.16.jar": "maven",
	})
	if err := maven.install(root, download, Default); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []Tool{jdk, maven} {
		if err := tool.install(root, noDownload, Default); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", "-ec", `
for n in 1 2; do
    . "$1/etc/profile.d/xsh-java.sh"
    . "$1/etc/profile.d/xsh-maven.sh"
done
echo "$JAVA_HOME $MAVEN_HOME $PATH"`, "sh", root)
	out, err := cmd.CombinedOutput()
	j, m := filepath.Join(root, Java.home), filepath.Join(root, Maven.home)
	want := j + " " + m + " " + m + "/bin:" + j + "/bin:/usr/bin:/bin"
	if err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("profile output %q, want %q, error %v", out, want, err)
	}
}

func TestRejectBrokenArchives(t *testing.T) {
	t.Setenv("JAVA_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(os.Getenv("JAVA_HOME"), "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/true", filepath.Join(os.Getenv("JAVA_HOME"), "bin/java")); err != nil {
		t.Fatal(err)
	}
	incomplete, download := testArchive(t, Maven, map[string]string{"bin/mvn": "mvn"})
	for _, tc := range []struct {
		tool Tool
		want string
	}{{Maven, "SHA-256 mismatch"}, {incomplete, "maven-core-3.9.16.jar"}} {
		root := t.TempDir()
		err := tc.tool.install(root, download, Default)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected %q, got %v", tc.want, err)
		}
		entries, err := os.ReadDir(filepath.Join(root, "opt"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("leftover installation: %v (%v)", entries, err)
		}
		if _, err := os.Stat(filepath.Join(root, "etc/profile.d/xsh-maven.sh")); !os.IsNotExist(err) {
			t.Fatalf("unexpected profile: %v", err)
		}
	}
}

func TestMavenRequiresJava(t *testing.T) {
	t.Setenv("JAVA_HOME", "")
	t.Setenv("PATH", t.TempDir())
	if err := Maven.install(t.TempDir(), noDownload, Default); err == nil || !strings.Contains(err.Error(), "xsh install java maven") {
		t.Fatalf("expected Java prerequisite error, got %v", err)
	}
}

func TestConflictingProfile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "etc/profile.d/xsh-maven.sh")
	if err := writeProfile(path, "custom", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	if err := os.Symlink("/bin/true", filepath.Join(root, "java")); err != nil {
		t.Fatal(err)
	}
	if err := Maven.install(root, noDownload, Default); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected profile conflict, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "custom" {
		t.Fatalf("profile changed: %q, %v", got, err)
	}
}

func TestRejectUnsafeExistingInstallation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, Maven.home, "bin")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if err := os.Symlink("/bin/true", filepath.Join(dir, "java")); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "mvn")
	if err := os.WriteFile(bin, []byte("original"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0777); err != nil {
		t.Fatal(err)
	}
	if err := Maven.install(root, noDownload, Default); err == nil || !strings.Contains(err.Error(), "unsafe ownership") {
		t.Fatalf("expected permissions error, got %v", err)
	}
	if data, err := os.ReadFile(bin); err != nil || string(data) != "original" {
		t.Fatalf("existing installation modified: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/profile.d/xsh-maven.sh")); !os.IsNotExist(err) {
		t.Fatalf("unexpected profile: %v", err)
	}
}

func TestGoArchiveForArchitecture(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		tool := goTool(arch)
		if tool.url != "https://go.dev/dl/go1.27.5.linux-"+arch+".tar.gz" || len(tool.digest) != 64 {
			t.Fatalf("unexpected Go download for %s: %+v", arch, tool)
		}
	}
	if goTool("amd64").digest == goTool("arm64").digest || goTool("386").digest != "" {
		t.Fatal("expected architecture-specific Go checksums")
	}
}

func TestInstallGo(t *testing.T) {
	if runtime.GOOS != "linux" || Go.digest == "" {
		t.Skip("unsupported Go host")
	}
	root := t.TempDir()
	home := filepath.Join(root, Go.home)
	files := map[string]string{
		"bin/go": "go", "bin/gofmt": "gofmt",
		"pkg/tool/linux_" + runtime.GOARCH + "/compile": "compile",
		"VERSION": "go1.27.5\ntime 2026-12-04T21:51:27Z\n",
	}
	tool, download := testArchive(t, Go, files)
	if err := tool.install(root, download, Default); err != nil {
		t.Fatal(err)
	}
	if err := tool.install(root, noDownload, Default); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-ec", `
. "$1/etc/profile.d/xsh-go.sh"
. "$1/etc/profile.d/xsh-go.sh"
echo "$GOROOT $GOPATH $PATH"`, "sh", root)
	cmd.Env = []string{"HOME=/home/example", "PATH=/usr/bin:/bin"}
	want := home + " /home/example/go " + home + "/bin:/home/example/go/bin:/usr/bin:/bin"
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("Go profile %q, want %q, error %v", out, want, err)
	}

	ver := filepath.Join(home, "VERSION")
	for _, v := range []string{"unrecognized", "go1.28.0"} {
		if err := os.WriteFile(ver, []byte(v), 0644); err != nil {
			t.Fatal(err)
		}
		if err := tool.install(root, download, Default); err == nil {
			t.Fatalf("should reject existing version %s", v)
		}
		if got, err := os.ReadFile(ver); err != nil || string(got) != v {
			t.Fatalf("changed existing version %q, error %v", got, err)
		}
	}

	const older = "go1.26.1"
	if err := os.WriteFile(ver, []byte(older), 0644); err != nil {
		t.Fatal(err)
	}
	if err := tool.install(root, download, Default); err == nil {
		t.Fatal("an old Go installation should require explicit replacement")
	}
	if err := Go.install(root, download, Force); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if got, err := os.ReadFile(ver); err != nil || string(got) != older {
		t.Fatalf("failed upgrade changed existing version %q, error %v", got, err)
	}
	if err := tool.install(root, download, Force); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(home + ".backup-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one backup: %v, error %v", backups, err)
	}
	if got, err := os.ReadFile(filepath.Join(backups[0], "VERSION")); err != nil || string(got) != older {
		t.Fatalf("invalid backup %q, error %v", got, err)
	}
	if err := tool.verify(home); err != nil {
		t.Fatal(err)
	}
}

func TestParallelAndForcedInstall(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JAVA_HOME", filepath.Join(root, "jdk"))
	putFile(t, root, "jdk/bin/java", "java")
	tool, download := testArchive(t, Maven, map[string]string{
		"bin/mvn": "new", "lib/maven-core-3.9.16.jar": "jar",
	})
	home := filepath.Join(root, tool.home)
	parallel := filepath.Join(root, tool.parallelHome())
	profile := filepath.Join(root, "etc/profile.d/xsh-maven.sh")
	original := putFile(t, home, "bin/mvn", "original")
	putFile(t, home, "lib/maven-core-3.8.7.jar", "jar")
	if err := tool.install(root, download, Alongside); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("side by side changed profile: %v", err)
	}
	check := func(path, want string) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s = %q, want %q (%v)", path, got, want, err)
		}
	}
	check(original, "original")
	check(filepath.Join(parallel, "bin/mvn"), "new")
	if err := writeProfile(profile, profileContent(tool.variable, home), false); err != nil {
		t.Fatal(err)
	}
	if err := tool.install(root, noDownload, Activate); err != nil {
		t.Fatal(err)
	}
	check(original, "original")
	check(profile, profileContent(tool.variable, parallel))
	if err := tool.install(root, download, Force); err != nil {
		t.Fatal(err)
	}
	check(original, "new")
	check(profile, profileContent(tool.variable, home))
	backups, _ := filepath.Glob(home + ".backup-*")
	if len(backups) != 1 {
		t.Fatalf("expected one backup, got %v", backups)
	}
	check(filepath.Join(backups[0], "bin/mvn"), "original")
	check(filepath.Join(parallel, "bin/mvn"), "new")
}

func TestForceLeavesUnrecognizedTargetsAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JAVA_HOME", filepath.Join(root, "jdk"))
	putFile(t, root, "jdk/bin/java", "java")
	original := putFile(t, root, Maven.home+"/bin/mvn", "custom")
	for _, test := range []struct{ name, want string }{
		{"missing version", "unrecognized directory"},
		{"custom profile", "refusing to overwrite"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "custom profile" {
				putFile(t, root, "etc/profile.d/xsh-maven.sh", "custom profile")
			}
			if err := Maven.install(root, noDownload, Force); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %s, got %v", test.want, err)
			}
			if got, err := os.ReadFile(original); err != nil || string(got) != "custom" {
				t.Fatalf("original modified: %q, %v", got, err)
			}
		})
	}
}
