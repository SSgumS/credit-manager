package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestReleaseTargetsSkipDarwinOnlyForBeta(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ ID, Run string } `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(content, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["targets"].Steps {
		if step.ID == "matrix" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("missing tag-aware release matrix")
	}
	for _, tc := range []struct {
		tag  string
		beta bool
	}{
		{"v1.10.2-beta02", true}, {"v1.9.6-beta.1", true},
		{"v1.10.2", false}, {"v2.0.0-rc1", false},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "github_output")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "GITHUB_REF_NAME="+tc.tag, "GITHUB_OUTPUT="+out)
			if log, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("select targets: %v\n%s", err, log)
			}
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			var matrix struct {
				Include []struct{ Goos, Goarch, Runner string }
			}
			if err := yaml.Unmarshal([]byte(strings.TrimPrefix(string(raw), "matrix=")), &matrix); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{"linux/amd64": true, "linux/arm64": true, "windows/amd64": true}
			if !tc.beta {
				want["darwin/amd64"], want["darwin/arm64"] = true, true
			}
			for _, target := range matrix.Include {
				key := target.Goos + "/" + target.Goarch
				if !want[key] || target.Runner == "" || (tc.beta && strings.HasPrefix(target.Runner, "macos-")) {
					t.Fatalf("unexpected target: %+v", target)
				}
				delete(want, key)
			}
			if len(want) != 0 {
				t.Fatalf("missing targets: %v", want)
			}
		})
	}
}

// TestReleaseChannelClassifiesPrerelease pins the publish contract: a tag with
// any suffix (beta/rc) must publish as a GitHub prerelease outside the Latest
// channel, and only a clean vX.Y.Z tag may become Latest. Regression coverage
// for the defect where softprops/action-gh-release received no prerelease
// input and beta tags published as full Latest releases.
func TestReleaseChannelClassifiesPrerelease(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				ID   string            `yaml:"id"`
				Uses string            `yaml:"uses"`
				Run  string            `yaml:"run"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(content, &workflow); err != nil {
		t.Fatal(err)
	}
	release, ok := workflow.Jobs["release"]
	if !ok {
		t.Fatal("release job missing")
	}

	var script string
	var publishWith map[string]string
	for _, step := range release.Steps {
		if step.ID == "channel" {
			script = strings.ReplaceAll(step.Run, "\r\n", "\n")
		}
		if strings.Contains(step.Uses, "softprops/action-gh-release") {
			publishWith = step.With
		}
	}
	if script == "" {
		t.Fatal("release channel classification step missing")
	}
	if publishWith == nil {
		t.Fatal("release publish step missing")
	}
	if publishWith["prerelease"] != "${{ steps.channel.outputs.prerelease }}" {
		t.Fatalf("publish step must pass prerelease from channel output, got %q", publishWith["prerelease"])
	}
	if publishWith["make_latest"] != "${{ steps.channel.outputs.latest }}" {
		t.Fatalf("publish step must pass make_latest from channel output, got %q", publishWith["make_latest"])
	}

	// Execute the workflow's own classification script verbatim against fixture
	// tags: GITHUB_REF_NAME and GITHUB_OUTPUT are the only environment the step
	// depends on, so a bash run with those two variables reproduces CI exactly.
	cases := []struct {
		tag        string
		prerelease string
		latest     string
	}{
		{"v1.10.2-beta01", "true", "false"},
		{"v1.9.6-beta.1", "true", "false"},
		{"v2.0.0-rc1", "true", "false"},
		{"v1.10.2", "false", "true"},
		{"v1.10.1", "false", "true"},
	}
	for _, tc := range cases {
		t.Run(tc.tag, func(t *testing.T) {
			outFile := filepath.Join(t.TempDir(), "github_output")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(),
				"GITHUB_REF_NAME="+tc.tag,
				"GITHUB_OUTPUT="+outFile,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("classification script failed: %v\n%s", err, out)
			}
			raw, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatal(err)
			}
			got := string(raw)
			if !strings.Contains(got, "prerelease="+tc.prerelease) {
				t.Fatalf("tag %s: expected prerelease=%s, got outputs:\n%s", tc.tag, tc.prerelease, got)
			}
			if !strings.Contains(got, "latest="+tc.latest) {
				t.Fatalf("tag %s: expected latest=%s, got outputs:\n%s", tc.tag, tc.latest, got)
			}
		})
	}
}
