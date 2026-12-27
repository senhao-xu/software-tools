package archiveinstall

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func detectionRoot(t *testing.T) string {
	t.Helper()
	for _, key := range []string{"PATH", "JAVA_HOME", "MAVEN_HOME", "M2_HOME", "GOROOT"} {
		t.Setenv(key, "")
	}
	return t.TempDir()
}

func putFile(t *testing.T, root, name, content string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDetectJava(t *testing.T) {
	root := detectionRoot(t)
	jdk := putFile(t, root, "/other/jdk/bin/java", "java")
	putFile(t, root, "/other/jdk/bin/javac", "javac")
	putFile(t, root, "/other/jdk/release", "JAVA_VERSION=\"1.8.0_511\"\n")
	jre := putFile(t, root, "/usr/lib/jvm/java-8/bin/java", "java")
	putFile(t, root, "/usr/lib/jvm/java-8/release", "JAVA_VERSION=\"1.8.0_511\"\n")
	alt := putFile(t, root, "/custom/java/bin/java", "java")
	putFile(t, root, "/custom/java/release", "JAVA_VERSION=\"21.0.7\"\n")
	t.Setenv("PATH", root)
	t.Setenv("JAVA_HOME", "/custom/java")
	if err := os.Symlink(jdk, filepath.Join(root, "java")); err != nil {
		t.Fatal(err)
	}
	want := []Installation{
		{jdk, "1.8.0_511", "PATH", true},
		{alt, "21.0.7", "JAVA_HOME", false},
		{jre, "1.8.0_511", "directory", false},
	}
	if got := Java.detect(root); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDetectGo(t *testing.T) {
	root := detectionRoot(t)
	for _, home := range []string{"/opt/go.backup-123", "/opt/go-1.27.5", "/sample/go", "/opt/.xsh-go-123/go"} {
		putFile(t, root, home+"/bin/go", "go")
		putFile(t, root, home+"/VERSION", "go1.27.5\ntime 2026-12-04T21:51:27Z\n")
	}
	t.Setenv("GOROOT", "/sample/go")
	t.Setenv("PATH", "/opt/.xsh-go-123/go/bin:/sample/go/bin:/sample/go/bin:/opt/go.backup-123/bin:/shim")
	shim := putFile(t, root, "/shim/go", "#!/bin/sh\necho unexpected > \"$MARKER\"\n")
	marker := filepath.Join(root, "marker")
	t.Setenv("MARKER", marker)
	want := []Installation{
		{filepath.Join(root, "sample/go/bin/go"), "go1.27.5", "PATH", true},
		{shim, "unknown", "PATH", false},
		{filepath.Join(root, "opt/go-1.27.5/bin/go"), "go1.27.5", "directory", true},
	}
	if got := Go.detect(root); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("detection executed candidate")
	}
}

func TestDetectMaven(t *testing.T) {
	root := detectionRoot(t)
	t.Setenv("MAVEN_HOME", "/project/maven")
	t.Setenv("M2_HOME", "/other/maven")
	legacy := putFile(t, root, "/project/maven/bin/mvn", "mvn")
	putFile(t, root, "/project/maven/lib/maven-core-3.8.7.jar", "jar")
	current := putFile(t, root, "/other/maven/bin/mvn", "mvn")
	putFile(t, root, "/other/maven/lib/maven-core-3.9.16.jar", "jar")
	want := []Installation{
		{legacy, "3.8.7", "MAVEN_HOME", false},
		{current, "3.9.16", "M2_HOME", true},
	}
	if got := Maven.detect(root); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDetectDpkg(t *testing.T) {
	if _, err := os.Stat("/usr/bin/dpkg-query"); err != nil {
		t.Skip("dpkg-query unavailable")
	}
	root := detectionRoot(t)
	putFile(t, root, "/var/lib/dpkg/status", `Package: maven
Status: install ok installed
Architecture: all
Version: 1:3.9.16-1
Maintainer: Test <test@example.com>
Description: Apache Maven

Package: removed
Status: deinstall ok config-files
Architecture: all
Version: 3.8.7-1
Maintainer: Test <test@example.com>
Description: Removed archive
`)
	putFile(t, root, "/var/lib/dpkg/info/maven.list", "/custom/maven/bin/mvn\n")
	putFile(t, root, "/var/lib/dpkg/info/removed.list", "/removed/bin/mvn\n")
	bin := putFile(t, root, "/custom/maven/bin/mvn", "mvn")
	putFile(t, root, "/custom/maven/lib/maven-core-3.x.jar", "jar")
	putFile(t, root, "/removed/bin/mvn", "mvn")
	for _, path := range []string{"", "/custom/maven/bin"} {
		t.Setenv("PATH", path)
		want := []Installation{{bin, "3.9.16", "dpkg (maven)", true}}
		if got := Maven.detect(root); !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}

	// A versioned jar is more precise than Debian's package revision.
	putFile(t, root, "/custom/maven/lib/maven-core-3.8.9.jar", "jar")
	want := []Installation{{bin, "3.8.9", "dpkg (maven)", false}}
	if got := Maven.detect(root); !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
