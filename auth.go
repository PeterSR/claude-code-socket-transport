package ccsock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// maxKeyFileBytes matches the cap Claude Code applies when reading an inbox
// auth key.
const maxKeyFileBytes = 4096

var (
	keyFileRe   = regexp.MustCompile(`^(\d+)\.[0-9a-f]{64}\.key$`)
	peerTokenRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// KeyFileName returns the auth-key filename a session with the given PID
// publishes for an inbox bound at socketPath: "<pid>.<sha256(path)>.key".
func KeyFileName(pid int, socketPath string) (string, error) {
	suffix, err := keyFileSuffix(socketPath)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(pid) + suffix, nil
}

// keyFileSuffix returns ".<sha256hex(canonical path)>.key".
func keyFileSuffix(socketPath string) (string, error) {
	canonical, err := canonicalSocketPath(socketPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return "." + hex.EncodeToString(sum[:]) + ".key", nil
}

type keyFile struct {
	PeerToken string `json:"peerToken"`
	ProcStart string `json:"procStart"`
}

// LookupToken finds the inbox auth token a session published for the inbox
// bound at socketPath.
//
// A session writes <config>/sessions/<listener pid>.<sha256(socket path)>.key
// when it binds its inbox, and removes it on shutdown. An empty token with a
// nil error means no key was published, which is not fatal: on macOS and Linux
// a session accepts unauthenticated frames, and the auth line only tells the
// receiver which permission class the sender belongs to.
//
// It looks in the directory ConfigDir names. A session of another account
// publishes its key there instead; Client finds it when it was given the
// Session, or when Client.Accounts includes the account.
func LookupToken(socketPath string) (string, error) {
	dir, err := SessionsDir()
	if err != nil {
		return "", err
	}
	return lookupToken([]string{dir}, socketPath, deadOwner)
}

// lookupToken is LookupToken over several sessions directories. A directory
// that cannot be read matters only when no other one holds a token. Keys that
// rank below min are ignored.
func lookupToken(dirs []string, socketPath string, min int) (string, error) {
	suffix, err := keyFileSuffix(socketPath)
	if err != nil {
		return "", err
	}

	// Several key files can name the same socket when a PID was recycled or a
	// previous owner died without cleaning up. Rank them the way Claude Code
	// does and take the best: a live owner whose start token still matches
	// beats a live owner we cannot corroborate, which beats a dead owner.
	bestToken, bestRank := "", -1
	var firstErr error
	for _, dir := range dirs {
		token, rank, err := bestKey(dir, suffix)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if rank >= min && rank > bestRank {
			bestToken, bestRank = token, rank
		}
	}
	if bestRank < 0 {
		return "", firstErr
	}
	return bestToken, nil
}

// bestKey returns the best key for a socket in one sessions directory, with
// rank -1 when there is none.
func bestKey(dir, suffix string) (string, int, error) {
	bestToken, bestRank := "", -1
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", -1, nil
		}
		return "", -1, fmt.Errorf("reading sessions directory %s: %w", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, suffix) {
			continue
		}
		m := keyFileRe.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		ownerPID, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		kf, err := readKeyFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if rank := rankKeyOwner(ownerPID, kf.ProcStart); rank > bestRank {
			bestToken, bestRank = kf.PeerToken, rank
		}
	}
	return bestToken, bestRank, nil
}

func readKeyFile(path string) (keyFile, error) {
	data, err := readSmallFile(path, maxKeyFileBytes)
	if err != nil {
		if errors.Is(err, errNotSmallFile) {
			return keyFile{}, fmt.Errorf("%s is not a readable key file", path)
		}
		return keyFile{}, err
	}
	var kf keyFile
	if err := json.Unmarshal(data, &kf); err != nil {
		return keyFile{}, err
	}
	if !peerTokenRe.MatchString(kf.PeerToken) {
		return keyFile{}, fmt.Errorf("%s has no well-formed peerToken", path)
	}
	return kf, nil
}

// The ranks rankKeyOwner gives.
const (
	deadOwner     = 0 // gone, or the PID is another process now
	liveOwner     = 1 // alive but unverifiable
	verifiedOwner = 2 // alive with a matching start token
)

// rankKeyOwner scores how much a key file's owning process corroborates it.
func rankKeyOwner(pid int, procStart string) int {
	if pid <= 1 || !processAlive(pid) {
		return deadOwner
	}
	if procStart == "" {
		return liveOwner
	}
	actual, err := processStartToken(pid)
	if err != nil {
		return liveOwner
	}
	if actual == procStart {
		return verifiedOwner
	}
	return deadOwner
}
