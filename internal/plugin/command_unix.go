//go:build unix

package plugin

func envKey(key string) string { return key }

func canonicalEnv(env map[string]string) map[string]string { return env }
