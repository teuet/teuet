package plugin

import (
	"crypto/rand"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// markEnv marks the processes of a run (SPEC §9.11). Its value is a chain of random parts: one of
// the run and one of each command inside it, also of a node that a check starts. Read it from the
// whole environment and not with os.Getenv: Go caches a test result only for the variables it read.
const markEnv = "TEUET_PROCESS_MARK"

// outputGrace is how long the output of a run's command is read after the command returned, when
// a process that it left holds it open.
const outputGrace = time.Second

// NewMark adds a new part to the mark in env. It returns the environment entry and that part, by
// which EndMarked finds the processes that got the entry and their children.
func NewMark(env []string) (entry, mark string) {
	mark = rand.Text()
	return markEnv + "=" + strings.Join(append(marksIn(env), mark), "."), mark
}

func marksIn(env []string) []string {
	for _, entry := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(entry, markEnv+"="); ok && value != "" {
			return strings.Split(value, ".")
		}
	}
	return nil
}

// endLeft ends what the returned command of a run left. Without marks on this system it ends the
// process group. A command without a mark belongs to no run, and what it started stays.
func endLeft(cmd *exec.Cmd) {
	if marks := marksIn(cmd.Env); len(marks) > 0 && !EndMarked(marks[len(marks)-1]) {
		killProcessGroup(cmd)
	}
}
