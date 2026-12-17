package hooks_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/hooks"
)

func TestScriptRunnerLocalSwitchIsolationAndTimeout(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 1. Node local switch OFF -> MUST be rejected with SCRIPTS_DISABLED_ON_NODE
	rej := hooks.RunScript(ctx, false, dir, hooks.ScriptSpec{
		HookID: "h1", HookRev: 1, Phase: "pre", Body: "echo should-not-run",
	})
	if rej.State != "rejected" || rej.Reason != "SCRIPTS_DISABLED_ON_NODE" {
		t.Fatalf("expected SCRIPTS_DISABLED_ON_NODE rejection, got %+v", rej)
	}

	// 2. Node local switch ON -> host secrets MUST NOT leak into script env
	t.Setenv("RESTIC_PASSWORD", "top-secret-repo-pass")
	okRes := hooks.RunScript(ctx, true, dir, hooks.ScriptSpec{
		HookID: "h2", HookRev: 1, Phase: "pre",
		Body:       "echo RP=$RESTIC_PASSWORD CUSTOM=$APP_TAG",
		AllowedEnv: map[string]string{"APP_TAG": "web1", "RESTIC_PASSWORD": "blocked"},
	})
	if okRes.State != "succeeded" || okRes.ExitCode != 0 {
		t.Fatalf("expected script success, got %+v", okRes)
	}
	if strings.Contains(okRes.OutputExcerpt, "top-secret") || strings.Contains(okRes.OutputExcerpt, "blocked") {
		t.Fatalf("secret leaked into script environment: %q", okRes.OutputExcerpt)
	}
	if !strings.Contains(okRes.OutputExcerpt, "CUSTOM=web1") {
		t.Fatalf("expected allowed env var, got %q", okRes.OutputExcerpt)
	}

	// 3. Timeout kills process group
	if _, err := os.Stat("/bin/sh"); err == nil {
		toRes := hooks.RunScript(ctx, true, dir, hooks.ScriptSpec{
			HookID: "h3", HookRev: 1, Phase: "post_success",
			Body:           "sleep 10",
			TimeoutSeconds: 1,
		})
		if toRes.State != "timeout" || toRes.Reason != "HOOK_TIMEOUT" {
			t.Fatalf("expected timeout, got %+v", toRes)
		}
	}
}
