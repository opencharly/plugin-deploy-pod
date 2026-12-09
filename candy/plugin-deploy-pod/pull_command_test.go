package deploypod

// pull_command_test.go — the production runner a `pull:` row's `command` arm uses. The bed
// exercises the url arm; these controls prove the command arm's runner itself: its exit status,
// its output, and its refusal of a row naming a user the host does not have.

import (
	"context"
	"strings"
	"testing"
)

func TestRunPullCommand_ReturnsOutputAndExit(t *testing.T) {
	out, _, exit, err := runPullCommand(context.Background(), "printf pull-ran", "")
	if err != nil || exit != 0 {
		t.Fatalf("runPullCommand: err=%v exit=%d", err, exit)
	}
	if strings.TrimSpace(out) != "pull-ran" {
		t.Fatalf("stdout = %q, want pull-ran", out)
	}
}

func TestRunPullCommand_NonZeroExitIsReportedNotAnError(t *testing.T) {
	_, stderr, exit, err := runPullCommand(context.Background(), "echo boom >&2; exit 3", "")
	if err != nil {
		t.Fatalf("a non-zero exit is the row's failure, not a runner error: %v", err)
	}
	if exit != 3 || !strings.Contains(stderr, "boom") {
		t.Fatalf("exit=%d stderr=%q, want 3 and boom", exit, stderr)
	}
}

func TestRunPullCommand_UnknownRunAsIsRefused(t *testing.T) {
	_, _, _, err := runPullCommand(context.Background(), "true", "no-such-user-charly-test")
	if err == nil || !strings.Contains(err.Error(), "no-such-user-charly-test") {
		t.Fatalf("an unknown run_as user must be named, got err=%v", err)
	}
}
