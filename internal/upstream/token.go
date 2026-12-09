package upstream

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// TokenRefresh is how often a file token is re-read (projected SA tokens rotate).
const TokenRefresh = time.Minute

// TokenSource returns the bearer token for upstream calls.
type TokenSource interface {
	Token() (string, error)
}

// StaticToken is a fixed token (local development: TOKEN=$(oc whoami -t)).
type StaticToken string

func (t StaticToken) Token() (string, error) { return string(t), nil }

// FileToken reads a token file and re-reads it every TokenRefresh.
type FileToken struct {
	Path string
	Now  func() time.Time

	mu      sync.Mutex
	token   string
	readAt  time.Time
	hasRead bool
}

func (f *FileToken) Token() (string, error) {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hasRead && now().Sub(f.readAt) < TokenRefresh {
		return f.token, nil
	}
	b, err := os.ReadFile(f.Path)
	if err != nil {
		if f.hasRead {
			// Keep serving the last good token; a rotated file may be briefly missing.
			return f.token, nil
		}
		return "", fmt.Errorf("read token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("token file is empty")
	}
	f.token, f.readAt, f.hasRead = tok, now(), true
	return tok, nil
}
