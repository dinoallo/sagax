package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TokenPrefix identifies sagax enrollment tokens. The format is
//
//	sagax1_<id>_<secret>          (no CA pin)
//	sagax1_<id>_<secret>_<pin>    (pin = base64url(SHA-256(CA certificate DER)))
//
// The optional pin lets the CLI verify the broker server certificate on the
// very first connection without shipping a separate CA file.
const TokenPrefix = "sagax1"

// Token is an enrollment token before it is handed to a user.
type Token struct {
	ID     string
	Secret string
	CAPin  []byte
}

// String renders the token in its wire format.
func (t Token) String() string {
	s := TokenPrefix + "." + t.ID + "." + t.Secret
	if len(t.CAPin) > 0 {
		s += "." + base64.RawURLEncoding.EncodeToString(t.CAPin)
	}
	return s
}

// NewToken generates a random token. If caPEM is not empty, the SHA-256 of
// the first certificate in it is embedded as a pin.
func NewToken(caPEM []byte) (Token, error) {
	id := make([]byte, 8)
	secret := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		return Token{}, fmt.Errorf("generate token id: %w", err)
	}
	if _, err := rand.Read(secret); err != nil {
		return Token{}, fmt.Errorf("generate token secret: %w", err)
	}
	t := Token{
		ID:     hex.EncodeToString(id),
		Secret: base64.RawURLEncoding.EncodeToString(secret),
	}
	if len(caPEM) > 0 {
		block, _ := pem.Decode(caPEM)
		if block == nil || block.Type != "CERTIFICATE" {
			return Token{}, errors.New("ca PEM must contain a CERTIFICATE block")
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return Token{}, fmt.Errorf("parse ca certificate: %w", err)
		}
		sum := sha256.Sum256(block.Bytes)
		t.CAPin = sum[:]
	}
	return t, nil
}

// ParseToken extracts the id, secret, and optional CA pin.
func ParseToken(raw string) (Token, error) {
	parts := splitToken(raw)
	if len(parts) < 3 || len(parts) > 4 || parts[0] != TokenPrefix {
		return Token{}, errors.New("invalid enrollment token")
	}
	t := Token{ID: parts[1], Secret: parts[2]}
	if t.ID == "" || t.Secret == "" {
		return Token{}, errors.New("invalid enrollment token")
	}
	if len(parts) == 4 {
		pin, err := base64.RawURLEncoding.DecodeString(parts[3])
		if err != nil || len(pin) != sha256.Size {
			return Token{}, errors.New("invalid enrollment token CA pin")
		}
		t.CAPin = pin
	}
	return t, nil
}

func splitToken(raw string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] == '.' {
			parts = append(parts, raw[start:i])
			start = i + 1
		}
	}
	return append(parts, raw[start:])
}

// HashSecret returns the hex SHA-256 of a token secret. Only this value is
// stored on the broker side.
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// secretMatches compares a stored hex hash with a presented secret in
// constant time.
func secretMatches(storedHex, secret string) bool {
	want, err := hex.DecodeString(storedHex)
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(want, sum[:]) == 1
}

// TokenRecord is the broker-side description of an enrollment token. The
// secret itself is never stored, only its SHA-256.
type TokenRecord struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
	// Role controls whether the token enrolls a regular client ("client", the
	// default) or an agent ("agent", which receives OU=agent).
	Role      string    `json:"role,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// MaxUses limits how many certificates one token can issue. Zero means
	// unlimited until the token expires.
	MaxUses int `json:"max_uses,omitempty"`
}

// TokenFile is the JSON document mounted into sagaxd.
type TokenFile struct {
	Tokens []TokenRecord `json:"tokens"`
}

// ReadTokenFile parses a token file.
func ReadTokenFile(path string) (TokenFile, error) {
	var tf TokenFile
	data, err := os.ReadFile(path)
	if err != nil {
		return tf, err
	}
	if err := json.Unmarshal(data, &tf); err != nil {
		return tf, fmt.Errorf("parse token file %s: %w", path, err)
	}
	return tf, nil
}

// Token use failures. The broker maps all of them to HTTP 401 but includes
// the reason so the CLI can print an actionable message.
var (
	ErrTokenInvalid   = errors.New("invalid enrollment token")
	ErrTokenExpired   = errors.New("enrollment token expired")
	ErrTokenExhausted = errors.New("enrollment token has already been used")
)

type tokenState struct {
	Version int            `json:"version"`
	Uses    map[string]int `json:"uses"`
}

// TokenStore validates one-time enrollment tokens. It reloads the token file
// when it changes on disk (for example when a mounted Secret is rotated) and
// persists per-token use counters to an optional state file.
type TokenStore struct {
	path      string
	statePath string
	logger    *log.Logger

	mu      sync.Mutex
	byID    map[string]TokenRecord
	uses    map[string]int
	modTime time.Time
	size    int64
	loaded  bool
}

// NewTokenStore creates a store over path. statePath is optional; without it
// use counters are in-memory only and reset when sagaxd restarts.
func NewTokenStore(path, statePath string, logger *log.Logger) *TokenStore {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &TokenStore{
		path:      path,
		statePath: statePath,
		logger:    logger,
		byID:      map[string]TokenRecord{},
		uses:      map[string]int{},
	}
}

// Count returns the number of loaded token records.
func (s *TokenStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	return len(s.byID)
}

// Authenticate validates a presented token and consumes one use.
func (s *TokenStore) Authenticate(raw string, now time.Time) (*Identity, error) {
	t, err := ParseToken(raw)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadLocked()
	rec, ok := s.byID[t.ID]
	if !ok {
		return nil, ErrTokenInvalid
	}
	if !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	if !secretMatches(rec.Hash, t.Secret) {
		return nil, ErrTokenInvalid
	}
	role, err := NormalizeRole(rec.Role)
	if err != nil {
		return nil, ErrTokenInvalid
	}
	if rec.MaxUses > 0 && s.uses[rec.ID] >= rec.MaxUses {
		return nil, ErrTokenExhausted
	}
	s.uses[rec.ID]++
	s.saveUsesLocked()
	return &Identity{
		Subject:   firstNonEmpty(rec.Subject, t.ID),
		Name:      firstNonEmpty(rec.Subject, t.ID),
		Role:      role,
		Method:    MethodToken,
		ExpiresAt: rec.ExpiresAt,
	}, nil
}

// reloadLocked refreshes the in-memory records when the file changed.
func (s *TokenStore) reloadLocked() {
	info, err := os.Stat(s.path)
	if err != nil {
		if s.loaded {
			s.logger.Printf("enrollment token file %s is no longer readable: %v", s.path, err)
		}
		s.byID = map[string]TokenRecord{}
		s.loaded = false
		return
	}
	if s.loaded && info.ModTime().Equal(s.modTime) && info.Size() == s.size {
		return
	}
	tf, err := ReadTokenFile(s.path)
	if err != nil {
		s.logger.Printf("reload enrollment token file %s: %v (keeping %d previous records)", s.path, err, len(s.byID))
		return
	}
	byID := make(map[string]TokenRecord, len(tf.Tokens))
	for _, rec := range tf.Tokens {
		if rec.ID == "" || rec.Hash == "" {
			continue
		}
		byID[rec.ID] = rec
	}
	s.byID = byID
	s.modTime = info.ModTime()
	s.size = info.Size()
	s.loaded = true
	if s.uses == nil {
		s.uses = map[string]int{}
	}
	if s.statePath != "" && len(s.uses) == 0 {
		s.loadUsesLocked()
	}
}

func (s *TokenStore) loadUsesLocked() {
	data, err := os.ReadFile(s.statePath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.logger.Printf("read enrollment state %s: %v", s.statePath, err)
		}
		return
	}
	var st tokenState
	if err := json.Unmarshal(data, &st); err != nil {
		s.logger.Printf("parse enrollment state %s: %v", s.statePath, err)
		return
	}
	for id, n := range st.Uses {
		if n > 0 {
			s.uses[id] = n
		}
	}
}

func (s *TokenStore) saveUsesLocked() {
	if s.statePath == "" {
		return
	}
	st := tokenState{Version: 1, Uses: map[string]int{}}
	for id, n := range s.uses {
		if n > 0 {
			st.Uses[id] = n
		}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		s.logger.Printf("encode enrollment state: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.statePath), 0o700); err != nil {
		s.logger.Printf("create enrollment state directory: %v", err)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.statePath), ".enroll-state-*")
	if err != nil {
		s.logger.Printf("write enrollment state: %v", err)
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		s.logger.Printf("write enrollment state: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		s.logger.Printf("write enrollment state: %v", err)
		return
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		s.logger.Printf("write enrollment state: %v", err)
		return
	}
	if err := os.Rename(name, s.statePath); err != nil {
		_ = os.Remove(name)
		s.logger.Printf("replace enrollment state: %v", err)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
