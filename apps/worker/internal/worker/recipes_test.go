package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MjxOro/homehost/apps/worker/internal/contract"
)

// Every step of every installable recipe renders, parses as bash and keeps
// the fixed-script rule (no leftover template actions, no user text slots).
// SETUP_SCRIPT_DUMP=<dir> also writes <recipe>.<n>.<step>.sh for smoke runs
// inside a throwaway box.
func TestSetupScriptsRenderAndParse(t *testing.T) {
	dump := os.Getenv("SETUP_SCRIPT_DUMP")
	for _, recipe := range []string{
		"node", "python", "docker", "minecraft_java", "minecraft_paper", "minecraft_fabric", "valheim",
	} {
		plan := contract.PlanSetup(recipe, "vm-medium")
		if plan == nil {
			t.Fatalf("%s has no setup plan", recipe)
		}
		for i, step := range plan.Steps {
			script, err := setupScript(step.ID, plan.HeapMb)
			if err != nil {
				t.Fatalf("%s/%s: %v", recipe, step.ID, err)
			}
			if strings.Contains(script, "{{") || strings.Contains(script, "<no value>") {
				t.Errorf("%s/%s: unrendered template", recipe, step.ID)
			}
			cmd := exec.Command("bash", "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s/%s: bash -n: %v\n%s", recipe, step.ID, err, out)
			}
			if dump != "" {
				name := filepath.Join(dump, recipe+"."+string(rune('0'+i))+"."+step.ID+".sh")
				if err := os.WriteFile(name, []byte(script), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestValheimConfigMatchesGameConfigKeys(t *testing.T) {
	script, err := setupScript("configure_valheim", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`SERVER_NAME="%s"`, `WORLD_NAME="%s"`, `SERVER_PASSWORD="%s"`, `SERVER_PUBLIC="false"`} {
		if !strings.Contains(script, line) {
			t.Errorf("server.env writer lacks %s", line)
		}
	}
	if !strings.Contains(script, `[ ! -e "$dir/server.env" ]`) {
		t.Error("existing server.env must never be overwritten")
	}
}

func TestJoinCodeRecipesHaveNoGameAddress(t *testing.T) {
	for recipe, want := range map[string]bool{"minecraft_paper": true, "minecraft_fabric": true, "valheim": false} {
		id := recipe
		got := contract.GameAddressOf(&id, "done", "box.example") != nil
		if got != want {
			t.Errorf("GameAddressOf(%s) set = %v, want %v", recipe, got, want)
		}
	}
}
