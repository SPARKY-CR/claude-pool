package commands

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"claude/internal/netutil"
)

const (
	repoSlug = "SPARKY-CR/claude-pool"
	// Installer and checksums come from the release assets of the
	// exact tag being installed. SHA256SUMS.txt is verified
	// against the embedded Ed25519 release public key
	// (release_signing.go) and the installer is checksum-verified
	// before it is executed (M1); any signature failure fails
	// closed once a key is embedded.
	releaseAssetFmt = "https://github.com/" + repoSlug + "/releases/download/%s/%s"
	releaseAPI      = "https://api.github.com/repos/" + repoSlug + "/releases/latest"
)

var releaseTagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$`)

func validReleaseTag(tag string) bool { return releaseTagRe.MatchString(tag) }

// verifyChecksumAsset checks data against the single SHA256SUMS
// line for name. Missing, duplicated or malformed lines fail
// closed: an unverifiable installer is never executed.
func verifyChecksumAsset(data []byte, sums, name string) error {
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	found := ""
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") == name {
			if found != "" {
				return fmt.Errorf("duplicate checksum line for %s", name)
			}
			found = strings.ToLower(fields[0])
		}
	}
	if found == "" {
		return fmt.Errorf("no checksum for %s in SHA256SUMS.txt", name)
	}
	if len(found) != 64 || found != want {
		return fmt.Errorf("checksum mismatch for %s; not installing", name)
	}
	return nil
}

// redirectAllowed limits update downloads to GitHub hosts over
// https, so a redirect cannot bounce the installer fetch (or the
// release metadata) to a third party.
func redirectAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "github.com" || host == "api.github.com" ||
		host == "raw.githubusercontent.com" ||
		strings.HasSuffix(host, ".githubusercontent.com")
}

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
	sums, err := downloadText(fmt.Sprintf(releaseAssetFmt, latest, "SHA256SUMS.txt"))
	if err != nil {
		return fmt.Errorf("could not download release checksums (%v); not updating unverified, retry or use the one-line install command from the README", err)
	}
	if releasePublicKeyB64 != "" {
		sig, err := downloadText(fmt.Sprintf(releaseAssetFmt, latest, "SHA256SUMS.txt.sig"))
		if err != nil {
			return fmt.Errorf("could not download release signature (%v); not updating unverified", err)
		}
		if err := verifyReleaseSignature(sums, sig, releasePublicKeyB64); err != nil {
			return fmt.Errorf("release signature verification failed (%v); not updating", err)
		}
		fmt.Println("      Release signature OK (" + latest + ")")
	} else {
		fmt.Println("      Warning: release signing key not embedded yet; checksum-only verification.")
	}
	script, err := downloadText(fmt.Sprintf(releaseAssetFmt, latest, "install.sh"))
	if err != nil {
		return fmt.Errorf("could not download installer (%v); retry, or use the one-line install command from the README", err)
	}
	if err := verifyChecksumAsset([]byte(script), sums, "install.sh"); err != nil {
		return fmt.Errorf("installer verification failed (%v); not executing it", err)
	}
	fmt.Println("      Installer checksum OK (" + latest + ")")
	tmp, err := os.CreateTemp("", "claude-pool-install-*.sh")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	tmp.Chmod(0o600)
	if _, err := tmp.WriteString(script); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	cmd := exec.Command("bash", tmp.Name())
	// Pin the installer to the exact tag just verified, so a
	// newer release landing mid-update cannot swap the payload.
	cmd.Env = append(os.Environ(), "INSTALL_DIR="+dir,
		"CLAUDE_POOL_VERSION="+latest)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("installer failed (%v); your accounts are untouched, retry %s update", err, SelfCmd())
	}
	fmt.Println("[3/3] Verifying new binary...")
	// Verify the binary the user actually runs (it may not be
	// named "claude"), and compare its version with the release
	// we just installed instead of printing whatever it says and
	// declaring success (C-34).
	binName := "claude"
	if exe, err := os.Executable(); err == nil && exe != "" {
		binName = filepath.Base(exe)
	}
	out, err := exec.Command(filepath.Join(dir, binName), "--version").Output()
	if err != nil {
		return fmt.Errorf("updated files installed but version check failed; run %s --version", SelfCmd())
	}
	got := strings.TrimSpace(string(out))
	fmt.Println("      " + disp(got))
	if !versionMatches(got, latest) {
		return fmt.Errorf("update did not take effect: installed binary reports %q, expected %s; your accounts are untouched, retry %s update", got, latest, SelfCmd())
	}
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
	if err := json.Unmarshal([]byte(body), &rel); err != nil ||
		!validReleaseTag(rel.TagName) {
		return "", fmt.Errorf("unexpected release response")
	}
	return rel.TagName, nil
}

func downloadText(url string) (string, error) {
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{ForceAttemptHTTP2: true, DialContext: netutil.DialContext},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || !redirectAllowed(req.URL.String()) {
				return fmt.Errorf("redirect to disallowed host %s", req.URL.Host)
			}
			return nil
		},
	}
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

// versionMatches reports whether --version output ("claude-pool
// v1.2.3") carries exactly the expected release version.
func versionMatches(versionOutput, latest string) bool {
	fields := strings.Fields(versionOutput)
	if len(fields) == 0 {
		return false
	}
	return parseVersion(fields[len(fields)-1]) == parseVersion(latest)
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
