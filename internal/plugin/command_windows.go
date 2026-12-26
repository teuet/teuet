package plugin

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

// npm's cmd-shim writes a relative target next to the .cmd. Launch that
// target directly, since cmd.exe cannot forward arbitrary argv via %*.
var npmTarget = regexp.MustCompile(`(?im)(?:^|[&\s])("%_prog%"\s+)?"%dp0%[\\/]([^"\r\n]+)"\s+%\*\s*$`)

func npmCommand(env []string, shim string) (target, node string, err error) {
	data, err := os.ReadFile(shim)
	if err != nil {
		return "", "", err
	}
	match := npmTarget.FindStringSubmatch(string(data))
	if match == nil {
		return "", "", fmt.Errorf("%s is not a supported npm command shim; configure the CLI executable directly", shim)
	}
	dir := filepath.Dir(shim)
	target = filepath.Join(dir, match[2])
	ext := strings.ToLower(filepath.Ext(target))
	switch {
	case ext == ".exe" && match[1] == "":
		return target, "", nil
	case match[1] != "" || ext == ".js" || ext == ".cjs" || ext == ".mjs":
		node = filepath.Join(dir, "node.exe")
		if commandFileExists(node) {
			return target, node, nil
		}
		node, err = windowsCommandPath(env, "node.exe")
		return target, node, err
	default:
		return "", "", fmt.Errorf("unsupported npm command target %s", target)
	}
}

func envKey(key string) string { return strings.ToUpper(key) }

func platformCommand(env []string, name string, args ...string) *exec.Cmd {
	path, err := windowsCommandPath(env, name)
	script := filepath.IsAbs(name) && (err != nil || strings.EqualFold(filepath.Ext(name), ".sh")) && hasShellShebang(name)
	if name == "sh" || script {
		path, err = shellPath(env)
		if err == nil {
			env = shellEnvironment(path, env)
		}
	}
	if script {
		args = append([]string{"--", name}, args...)
	}
	if err != nil {
		return &exec.Cmd{Path: name, Err: err}
	}
	if strings.EqualFold(filepath.Ext(path), ".cmd") {
		target, node, err := npmCommand(env, path)
		if err != nil {
			return &exec.Cmd{Path: path, Err: err}
		}
		path = target
		if node != "" {
			path, args = node, append([]string{target}, args...)
		}
	}
	return &exec.Cmd{Path: path, Env: env, Args: append([]string{path}, args...)}
}

// Resolve the executable without searching the working directory. An explicit
// PATH can differ from the node's PATH, for example during a check.
func windowsCommandPath(env []string, name string) (string, error) {
	if strings.ContainsAny(name, `\:/`) {
		return exec.LookPath(name)
	}
	if env == nil {
		return exec.LookPath(name)
	}
	exts := envValue(env, "PATHEXT")
	if exts == "" {
		exts = ".COM;.EXE;.BAT;.CMD"
	}
	for _, dir := range filepath.SplitList(envValue(env, "PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, name)
		if filepath.Ext(name) != "" && commandFileExists(path) {
			return path, nil
		}
		for _, ext := range strings.Split(exts, ";") {
			if ext != "" && commandFileExists(path+ext) {
				return path + ext, nil
			}
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func commandFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Custom adapters can also be explicit POSIX shell scripts.
func hasShellShebang(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	header := make([]byte, 32)
	n, _ := io.ReadFull(f, header)
	line, _, _ := strings.Cut(string(header[:n]), "\n")
	switch strings.TrimSpace(line) {
	case "#!/bin/sh", "#!/usr/bin/env sh":
		return true
	}
	return false
}

func canonicalEnv(env map[string]string) map[string]string {
	if env == nil {
		return nil
	}
	out := make(map[string]string, len(env))
	for _, key := range slices.Sorted(maps.Keys(env)) {
		out[envKey(key)] = env[key]
	}
	return out
}

// MSYS interprets escaped double quotes differently outside a quoted
// argument. Keep each argument to its shell inside quotes.
func windowsCommandLine(cmd *exec.Cmd) string {
	if !strings.EqualFold(filepath.Base(cmd.Path), "sh.exe") {
		return windows.ComposeCommandLine(cmd.Args)
	}
	line := windows.ComposeCommandLine(cmd.Args[:1])
	for _, arg := range cmd.Args[1:] {
		// A temporary leading space forces EscapeArg to quote the whole argument.
		quoted := windows.EscapeArg(" " + arg)
		line += ` "` + quoted[2:]
	}
	return line
}
