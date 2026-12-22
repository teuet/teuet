//go:build !unix

package nodeagent

// processGroupAlive and signalGroup have no portable non-Unix implementation; without
// them a recorded row can never be verified as the node's own process, so it is left
// alone (K1: an unknown process is never killed) rather than guessed at.
func processGroupAlive(int) bool { return false }

func processAlive(int) bool { return false }

func signalGroup(int, groupSignal) {}

func lockFile(string) (func(), error) { return func() {}, nil }
