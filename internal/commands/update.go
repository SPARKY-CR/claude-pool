package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"claude/internal/netutil"
)

const (
	repoSlug        = "SPARKY-CR/claude-pool"
	installerURLFmt = "https://raw.githubusercontent.com/" + repoSlug + "/%s/install.sh" // pinned to release tag, never main (audit M1)
	releaseAPI      = "https://api.github.com/repos/" + repoSlug + "/releases/latest"
)

// Update: claude update [--check]
// Numbered steps, never silent: check latest release, compare with
// the running version, then run the official installer into this
// binary's own folder. Accounts/config in $HOME are untouched.
func Update(current string, args []string) error {
	checkOnly := false
	for _, a := range args {
		switch a {
		case "--check":
			checkOnly = true
		default:
			return fmt.Errorf("usage: %s update [--check]", SelfCmd())
		}
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("self-update is not supported on Windows; download the new zip from https://github.com/%s/releases", repoSlug)
	}
	printBanner("Claude update", "Accounts and settings are kept.")
	fmt.Println("[1/3] Checking latest release...")
	latest, err := latestRelease()
	if err != nil {
		return fmt.Errorf("could not check for updates (%v); check your connection and retry", err)
	}
	fmt.Printf("      Installed: %s\n", orDefault(current, "dev"))
	fmt.Printf("      Latest   : %s\n", latest)
	if !newerVersion(latest, current) {
		fmt.Println("Already up to date. Nothing to do.")
		return nil
	}
	if checkOnly {
		fmt.Printf("[2/3] Update available. Run: %s update\n", SelfCmd())
		return nil
	}
	dir := InstallDir()
	if dir == "" {
		return fmt.Errorf("could not find this binary's folder; reinstall with the one-line installer from the README")
	}
	fmt.Printf("[2/3] Downloading installer and updating in %s ...\n", dir)
	script, err := downloadText(fmt.Sprintf(installerURLFmt, latest))
	if err != nil {
		return fmt.Errorf("could not download installer (%v); retry, or use the one-line install command from the README", err)
	}
	tmp, err := os.CreateTemp("", "claude-pool-install-*.sh")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(script); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	cmd := exec.Command("bash", tmp.Name())
	cmd.Env = append(os.Environ(), "INSTALL_DIR="+dir)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("installer failed (%v); your accounts are untouched, retry %s update", err, SelfCmd())
	}
	fmt.Println("[3/3] Verifying new binary...")
	out, err := exec.Command(filepath.Join(dir, "claude"), "--version").Output()
	if err != nil {
		return fmt.Errorf("updated files installed but version check failed; run %s --version", SelfCmd())
	}
	fmt.Println("      " + strings.TrimSpace(string(out)))
	fmt.Println("\nUpdate done. Accounts and settings were kept.")
	fmt.Printf("Next: %s accounts   (check account health)\n", SelfCmd())
	return nil
}

func latestRelease() (string, error) {
	body, err := downloadText(releaseAPI)
	if err != nil {
		return "", err
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal([]byte(body), &rel); err != nil || rel.TagName == "" {
		return "", fmt.Errorf("unexpected release response")
	}
	return rel.TagName, nil
}

func downloadText(url string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{ForceAttemptHTTP2: true, DialContext: netutil.DialContext}}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return string(b), err
}

// newerVersion compares vX.Y.Z tags; a dev build always updates.
func newerVersion(latest, current string) bool {
	if current == "" || current == "dev" {
		return true
	}
	l, c := parseVersion(latest), parseVersion(current)
	for i := 0; i < 3; i++ {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parseVersion(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.Split(v, ".") {
		if i > 2 {
			break
		}
		out[i], _ = strconv.Atoi(part)
	}
	return out
}
