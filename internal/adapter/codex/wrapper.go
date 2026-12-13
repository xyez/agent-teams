package codex

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const accountNativeEnv = "AGT_CODEX_ACCOUNT_NATIVE"

func IsAccountRun(args []string) bool {
	return len(args) >= 2 && args[0] == "account" && (args[1] == "run" || args[1] == "--")
}

// ManagedAccountLaunch passes the same session flags as direct launch, keeping
// the native hook source independent of the account wrapper's per-run home.
func ManagedAccountLaunch(program string, args, env []string, dir string, managedArgs []string, final ...[]string) ([]string, []string, error) {
	if !IsAccountRun(args) {
		if !isAccountWrapper(program) {
			return args, env, nil
		}
		args = append([]string{"account", "--"}, args...)
	}
	configured := append(os.Environ(), env...)
	root, err := accountRoot(configured)
	if err != nil {
		return nil, nil, err
	}
	shim := filepath.Join(dir, "agt-codex-native")
	native, err := findAccountNative(program, configured)
	if err != nil {
		return nil, nil, err
	}
	var finalArgs []string
	if len(final) > 0 {
		finalArgs = final[0]
	}
	if err := writeAccountShim(shim, native, managedArgs, finalArgs); err != nil {
		return nil, nil, err
	}
	return args, append(env, "CODEX_ACCOUNTS_ROOT="+root, "CX_CODEX_BIN="+shim, accountNativeEnv+"="+native), nil
}

// The deployed wrapper declares its account layout at the top of the script.
// Identify that convention without executing the program or probing the account.
func isAccountWrapper(program string) bool {
	path, err := exec.LookPath(program)
	if err != nil {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	header, err := io.ReadAll(io.LimitReader(file, 4096))
	if err != nil {
		return false
	}
	script := string(header)
	return strings.HasPrefix(script, "#!") && strings.Contains(script, "CODEX_ACCOUNTS_ROOT") &&
		strings.Contains(script, "/.layout-version") && strings.Contains(script, "/.default-account")
}

func accountRoot(env []string) (string, error) {
	root := envValue(env, "CODEX_ACCOUNTS_ROOT")
	if root == "" {
		root = filepath.Join(envValue(env, "HOME"), ".codex-accounts")
	}
	if !filepath.IsAbs(root) {
		return "", errors.New("codex account root must be an absolute path")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("codex account root: %w", err)
	}
	return root, nil
}

func accountAttachment(server, tui Command, home string) (Command, error) {
	if !filepath.IsAbs(home) || server.Executable != tui.Executable {
		return tui, nil
	}
	configured := append(os.Environ(), server.Env...)
	root, err := accountRoot(configured)
	if err != nil {
		return tui, nil
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return tui, nil
	}
	relative, err := filepath.Rel(root, home)
	if err != nil {
		return tui, nil
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) != 6 || parts[0] != "instances" || parts[3] != "runs" ||
		!strings.HasPrefix(parts[4], "run.") || parts[5] != "home" {
		return tui, nil
	}

	native := ""
	if IsAccountRun(server.Args) {
		native = envValue(configured, accountNativeEnv)
	}
	if IsAccountRun(tui.Args) {
		tui.Args = accountNativeArgs(tui.Args)
	}
	if native == "" {
		native, err = findAccountNative(server.Executable, configured)
		if err != nil {
			return Command{}, err
		}
	}
	tui.Executable = native
	tui.Env = append(tui.Env, "CODEX_HOME="+home, "CODEX_SQLITE_HOME="+filepath.Join(root, "shared"))
	return tui, nil
}

func accountNativeArgs(args []string) []string {
	if args[1] == "--" {
		return args[2:]
	}
	var native []string
	for i := 3; i < len(args); i++ {
		switch args[i] {
		case "--env":
			i++
		case "--":
			return append(native, args[i+1:]...)
		default:
			native = append(native, args[i])
		}
	}
	return native
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], prefix); ok {
			return value
		}
	}
	return ""
}

func findAccountNative(wrapper string, env []string) (string, error) {
	resolve := func(path string) string {
		path, err := filepath.EvalSymlinks(path)
		if err != nil {
			return ""
		}
		full, err := filepath.Abs(path)
		if err != nil {
			return ""
		}
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return ""
		}
		return full
	}
	find := func(program string, skip string) string {
		if strings.ContainsRune(program, filepath.Separator) {
			return resolve(program)
		}
		for _, dir := range filepath.SplitList(envValue(env, "PATH")) {
			if candidate := resolve(filepath.Join(dir, program)); candidate != "" && candidate != skip {
				return candidate
			}
		}
		return ""
	}
	outer := find(wrapper, "")
	if override := envValue(env, "CX_CODEX_BIN"); override != "" {
		if candidate := resolve(override); candidate != "" && candidate != outer {
			return candidate, nil
		}
		return "", errors.New("codex account run: CX_CODEX_BIN must name the native Codex executable")
	}
	if native := find("codex", outer); native != "" {
		return native, nil
	}
	return "", errors.New("codex account run: native Codex executable not found; configure CX_CODEX_BIN")
}

func writeAccountShim(path, native string, args, finalArgs []string) error {
	shell := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	command := []string{shell(native)}
	for _, arg := range args {
		command = append(command, shell(arg))
	}
	command = append(command, `"$@"`)
	for _, arg := range finalArgs {
		command = append(command, shell(arg))
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %s\n", strings.Join(command, " "))
	return os.WriteFile(path, []byte(script), 0700)
}
