package archiveinstall

import (
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Installation describes the resolved executable. Unknown versions count as
// installations for conflict handling, but never match a pinned release.
type Installation struct {
	Path, Version, Source string
	Matches               bool
}

func (t Tool) command() string {
	if t.Name == Maven.Name {
		return "mvn"
	}
	return t.Name
}

func (t Tool) Detect() []Installation { return t.detect("/") }

func (t Tool) detect(root string) []Installation {
	var found []Installation
	seen := make(map[string]int)
	prefix := strings.TrimSuffix(root, "/") + "/"
	add := func(path, source, pkgVersion string) {
		if !filepath.IsAbs(path) {
			return
		}
		if !strings.HasPrefix(path, prefix) {
			path = filepath.Join(root, path)
		}
		path, err := filepath.EvalSymlinks(path)
		if err != nil || !strings.HasPrefix(path, prefix) ||
			strings.Contains(path, ".backup-") || strings.Contains(path, "/.xsh-") {
			return
		}
		i, ok := seen[path]
		if !ok {
			if !executable(path) {
				return
			}
			i = len(found)
			seen[path] = i
			found = append(found, Installation{Path: path, Source: source})
		}
		if pkgVersion != "" {
			found[i].Source = source
			found[i].Version = pkgVersion
		}
	}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		add(filepath.Join(dir, t.command()), "PATH", "")
	}
	addHome := func(home, source string) {
		add(filepath.Join(home, "bin", t.command()), source, "")
	}
	addHome(os.Getenv(t.variable), t.variable)
	if t.Name == Maven.Name {
		addHome(os.Getenv("M2_HOME"), "M2_HOME")
	}
	addHome(t.home, "install directory")
	addHome("/usr/local", "directory")
	addHome("/usr", "directory")
	patterns := map[string][]string{
		"java":  {"/usr/lib/jvm/*", "/usr/lib/java/*", "/opt/jdk*", "/opt/java*", "/opt/java/*", "/usr/local/jdk*", "/usr/local/java*"},
		"go":    {"/usr/local/go*", "/usr/lib/go*", "/opt/go*"},
		"maven": {"/usr/share/maven*", "/opt/apache-maven*", "/opt/maven*", "/usr/local/apache-maven*", "/usr/local/maven*"},
	}
	for _, pattern := range patterns[t.Name] {
		homes, _ := filepath.Glob(filepath.Join(root, pattern))
		for _, home := range homes {
			addHome(home, "directory")
		}
	}
	t.dpkgExecutables(root, add)
	for i := range found {
		t.identify(&found[i])
	}
	return found
}

func (t Tool) identify(item *Installation) {
	home := filepath.Dir(filepath.Dir(item.Path))
	if t.Name == Java.Name && filepath.Base(home) == "jre" && executable(filepath.Join(home, "../bin/javac")) {
		home = filepath.Dir(home)
	}
	if v := t.versionAt(home); v != "" {
		item.Version = v
	} else if item.Version == "" {
		item.Version = "unknown"
		return
	} else {
		// A Debian package version may include an epoch and packaging revision.
		if _, v, ok := strings.Cut(item.Version, ":"); ok {
			item.Version = v
		}
		if i := strings.LastIndexByte(item.Version, '-'); i > 0 {
			item.Version = item.Version[:i]
		}
	}
	switch t.Name {
	case Java.Name:
		item.Matches = item.Version == JavaVersion && executable(filepath.Join(home, "bin/javac"))
	case Go.Name:
		item.Matches = strings.TrimPrefix(item.Version, "go") == GoVersion
	case Maven.Name:
		item.Matches = item.Version == MavenVersion
	}
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0
}

// Use the system dpkg database rather than running anything found on PATH.
// An executable might be registered at a custom location or via alternatives.
func (t Tool) dpkgExecutables(root string, add func(path, source, pkgVersion string)) {
	db := filepath.Join(root, "var/lib/dpkg")
	if _, err := os.Stat(filepath.Join(db, "status")); err != nil {
		return
	}
	admindir := "--admindir=" + db
	const query = "/usr/bin/dpkg-query"
	out, _ := exec.Command(query, admindir, "-S", "*/bin/"+t.command()).Output()
	files := make(map[string][]string)
	const format = `${binary:Package}\t${db:Status-Status}\t${Version}\n`
	args := []string{admindir, "-W", "-f=" + format, "--"}
	for line := range strings.SplitSeq(string(out), "\n") {
		pkg, path, ok := strings.Cut(line, ": ")
		if !ok || !filepath.IsAbs(path) {
			continue
		}
		if _, seen := files[pkg]; !seen {
			args = append(args, pkg)
		}
		files[pkg] = append(files[pkg], path)
	}
	if len(files) == 0 {
		return
	}
	out, _ = exec.Command(query, args...).Output()
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) == 3 && fields[1] == "installed" {
			for _, path := range files[fields[0]] {
				add(path, "dpkg ("+fields[0]+")", fields[2])
			}
		}
	}
}

var numericVersion = regexp.MustCompile(`^[0-9]+([._+][0-9]+)*(-[[:alnum:].-]+)?$`)

// Read passive metadata only. In particular, do not run an arbitrary mvn,
// java or go from the invoking user's environment with elevated privileges.
func (t Tool) versionAt(home string) string {
	file := "release"
	switch t.Name {
	case Maven.Name:
		entries, _ := os.ReadDir(filepath.Join(home, "lib"))
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, "maven-core-") && strings.HasSuffix(name, ".jar") && !entry.IsDir() {
				if v := strings.TrimSuffix(strings.TrimPrefix(name, "maven-core-"), ".jar"); numericVersion.MatchString(v) {
					return v
				}
			}
		}
		return ""
	case Go.Name:
		file = "VERSION"
	}
	path := filepath.Join(home, file)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if t.Name == Go.Name {
		v, _, _ := strings.Cut(string(data), "\n")
		if version.IsValid(v) && numericVersion.MatchString(strings.TrimPrefix(v, "go")) {
			return v
		}
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if raw, ok := strings.CutPrefix(line, "JAVA_VERSION="); ok {
			if v := strings.Trim(raw, "\""); numericVersion.MatchString(v) {
				return v
			}
		}
	}
	return ""
}
