// Command build creates a staged Aporto CLIProxyAPI binary from a clean checkout.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	module = "github.com/router-for-me/CLIProxyAPI/v8"
	helps  = module + "/internal/runtime/executor/helps."
)

func profileFlags(target, digest, dir, channel string, requireMac bool) (string, error) {
	flags := "-X " + module + "/sdk/cliproxy/executor.defaultSingleAttempt=1 -X " + helps + "devinPingDiagnostics=1"
	if digest != "" {
		if _, err := hex.DecodeString(digest); err != nil || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
			return "", errors.New("APORTO_DEVIN_GUARD_SHA256 must be a lowercase SHA-256 digest")
		}
		flags += " -X " + helps + "devinJSONPrefixGuardDigest=" + digest
	}
	if !requireMac && dir == "" && channel == "" {
		return flags, nil
	}
	id, err := strconv.ParseInt(channel, 10, 64)
	if target != "darwin" || digest == "" || !path.IsAbs(dir) || strings.ContainsAny(dir, "'\r\n") || err != nil || id < 1 {
		return "", errors.New("Mac diagnostics require a Darwin target, guard digest, absolute directory without single quotes and a positive channel ID")
	}
	// Quote the whole -X argument so a directory containing spaces stays one value.
	return flags + " -X '" + helps + "devinJSONDiagnosticDirectory=" + dir + "' -X " + helps + "devinMCP403ChannelID=" + channel, nil
}

func cleanCommit() (string, error) {
	head, err := exec.Command("git", "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("read git revision: %w", err)
	}
	status, err := exec.Command("git", "status", "--porcelain", "--untracked-files=normal").Output()
	if err != nil || len(status) != 0 {
		return "", errors.New("a clean checkout is required")
	}
	return strings.TrimSpace(string(head)), nil
}

func run() error {
	requireMac := flag.Bool("mac-diagnostics", false, "require all private macOS diagnostic settings")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected build arguments")
	}
	target := os.Getenv("GOOS")
	if target == "" {
		target = runtime.GOOS
	}
	digest := os.Getenv("APORTO_DEVIN_GUARD_SHA256")
	dir := os.Getenv("APORTO_DEVIN_DIAGNOSTIC_DIR")
	profile, err := profileFlags(target, digest, dir, os.Getenv("APORTO_DEVIN_MCP403_CHANNEL_ID"), *requireMac)
	if err != nil {
		return err
	}
	commit, err := cleanCommit()
	if err != nil {
		return err
	}
	stamp := time.Now().UTC().Format(time.RFC3339)
	flags := "-s -w -X main.Version=8.1.8 -X main.Commit=" + commit + " -X main.BuildDate=" + stamp + " " + profile
	if err = os.MkdirAll("bin", 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp("bin", "aporto-"+commit[:12]+"-")
	if err != nil {
		return err
	}
	output := filepath.Join(stage, "cli-proxy-api")
	if target == "windows" {
		output += ".exe"
	}
	cmd := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=true", "-ldflags", flags, "-o", output, "./cmd/server")
	// Local workspaces and GOFLAGS overlays must not silently replace committed code.
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOENV=off")
	// A failed linker can echo its arguments, including local settings.
	if digest == "" {
		cmd.Stderr = os.Stderr
	}
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("build server: %w", err)
	}
	verified := false
	defer func() {
		if !verified {
			_ = os.Remove(output)
		}
	}()
	if runtime.GOOS == "darwin" && target == "darwin" {
		if err = exec.Command("codesign", "--force", "--sign", "-", output).Run(); err != nil {
			return fmt.Errorf("sign server: %w", err)
		}
		if err = exec.Command("codesign", "--verify", "--strict", output).Run(); err != nil {
			return fmt.Errorf("verify signature: %w", err)
		}
	}
	if current, errCheck := cleanCommit(); errCheck != nil || current != commit {
		return errors.New("checkout changed during build")
	}
	f, err := os.Open(output)
	if err != nil {
		return err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, f); err != nil {
		return err
	}
	verified = true
	fmt.Printf("commit=%s built=%s single_attempt=1 devin_ping=1 guard=%t mac_diagnostics=%t\nsha256=%x  %s\n", commit, stamp,
		digest != "", dir != "", sum.Sum(nil), output)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
