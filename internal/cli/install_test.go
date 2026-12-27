package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestResolveInstallPlan(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		want     []string
		archives []string
		wantErr  bool
	}{
		{
			name: "alias expansion",
			args: []string{"python"},
			want: []string{"python3", "python3-pip", "python-is-python3"},
		},
		{
			name: "nodejs alias maps to nodejs package",
			args: []string{"nodejs"},
			want: []string{"nodejs"},
		},
		{
			name:     "go uses an archive without apt",
			args:     []string{"go", "go"},
			archives: []string{"go"},
		},
		{
			name:     "java uses an archive",
			args:     []string{"java"},
			archives: []string{"java"},
		},
		{
			name:     "maven uses an archive",
			args:     []string{"maven"},
			archives: []string{"maven"},
		},
		{
			name:     "install java before maven and skip apt",
			args:     []string{"maven", "java", "maven"},
			archives: []string{"java", "maven"},
		},
		{
			name:     "only non-archive targets reach apt",
			args:     []string{"go", "java", "htop", "maven", "nodejs", "java"},
			archives: []string{"java", "maven", "go"},
			want:     []string{"htop", "nodejs"},
		},
		{
			name: "nodejs with passthrough merges into one list",
			args: []string{"nodejs", "htop"},
			want: []string{"nodejs", "htop"},
		},
		{
			name: "unknown name passes through verbatim",
			args: []string{"htop"},
			want: []string{"htop"},
		},
		{
			name: "alias and passthrough merge into one list",
			args: []string{"python", "htop"},
			want: []string{"python3", "python3-pip", "python-is-python3", "htop"},
		},
		{
			name: "duplicate args deduplicated preserving order",
			args: []string{"htop", "python", "htop"},
			want: []string{"htop", "python3", "python3-pip", "python-is-python3"},
		},
		{
			name:    "docker is reserved",
			args:    []string{"docker"},
			wantErr: true,
		},
		{
			name:    "k8s is reserved",
			args:    []string{"k8s"},
			wantErr: true,
		},
		{
			name:    "reserved name rejected even alongside other packages",
			args:    []string{"htop", "docker"},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := resolveInstallPlan(tt.args)
			got := plan.packages
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveInstallPlan(%v) = %v, want error", tt.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveInstallPlan(%v) error: %v", tt.args, err)
			}
			var names []string
			for _, tool := range plan.archives {
				names = append(names, tool.Name)
			}
			if !slices.Equal(names, tt.archives) {
				t.Fatalf("archives = %v, want %v", names, tt.archives)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("resolveInstallPlan(%v) = %v, want %v", tt.args, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("resolveInstallPlan(%v) = %v, want %v", tt.args, got, tt.want)
				}
			}
		})
	}
}

func TestCollectInstallPreHooks(t *testing.T) {
	const nodeSetup = "set -o pipefail && curl -fsSL https://deb.nodesource.com/setup_24.x | bash -"

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "nodejs has the NodeSource setup hook",
			args: []string{"nodejs"},
			want: []string{nodeSetup},
		},
		{
			name: "hook runs once even with duplicate args",
			args: []string{"nodejs", "nodejs"},
			want: []string{nodeSetup},
		},
		{
			name: "hookless names return no hooks",
			args: []string{"python", "htop"},
			want: nil,
		},
		{
			name: "mixed args keep only names with hooks",
			args: []string{"htop", "nodejs"},
			want: []string{nodeSetup},
		},
		{
			name: "archives have no apt hooks",
			args: []string{"java", "maven", "java", "go"},
		},
		{
			name: "mixed installs use only the nodejs hook",
			args: []string{"java", "nodejs", "maven"},
			want: []string{nodeSetup},
		},
		{
			name: "hookless names including maven return no hooks",
			args: []string{"python", "java", "maven", "htop"},
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := collectInstallPreHooks(tt.args)
			if len(got) != len(tt.want) {
				t.Fatalf("collectInstallPreHooks(%v) = %v, want %v", tt.args, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("collectInstallPreHooks(%v) = %v, want %v", tt.args, got, tt.want)
				}
			}
		})
	}
}

func TestNeedsPostHookUpdate(t *testing.T) {
	if !needsPostHookUpdate([]string{"some hook"}) {
		t.Fatal("needsPostHookUpdate with one hook = false, want true")
	}
	if !needsPostHookUpdate(collectInstallPreHooks([]string{"nodejs"})) {
		t.Fatal("needsPostHookUpdate for nodejs = false, want true")
	}
	if needsPostHookUpdate(collectInstallPreHooks([]string{"python", "java", "maven", "htop"})) {
		t.Fatal("needsPostHookUpdate with no hooks = true, want false")
	}
	if needsPostHookUpdate(nil) {
		t.Fatal("needsPostHookUpdate(nil) = true, want false")
	}
}

func TestInstallReservedNamesIncludeHint(t *testing.T) {
	for _, name := range []string{"docker", "k8s"} {
		_, err := resolveInstallPlan([]string{name})
		if err == nil {
			t.Fatalf("resolveInstallPlan(%q) should error", name)
		}
		want := "xsh " + name
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("resolveInstallPlan(%q) error %q should hint at %q", name, err.Error(), want)
		}
	}
}

func TestInstallCmdRequiresArgs(t *testing.T) {
	cmd := NewInstallCmd()
	cmd.SetArgs([]string{})
	// Silence output; we only care about the usage error.
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.Execute()
	if err == nil {
		t.Fatal("install with no args should fail with a usage error")
	}
}

func TestInstallCmdRegisteredShape(t *testing.T) {
	cmd := NewInstallCmd()
	if cmd.Name() != "install" {
		t.Fatalf("command name = %q, want %q", cmd.Name(), "install")
	}
	if cmd.Args == nil {
		t.Fatal("install command must declare an Args validator")
	}
	if err := cmd.Args(cmd, []string{"htop"}); err != nil {
		t.Fatalf("Args should accept one package: %v", err)
	}
	if err := cmd.Args(cmd, nil); err == nil {
		t.Fatal("Args should reject empty args")
	}
}
