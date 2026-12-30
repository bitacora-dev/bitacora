package hubauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // RFC 6238's required default algorithm.
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	DefaultLocalAuthPath                = "/etc/bitacora/local-auth.json"
	DefaultLocalAuthKeyPath             = "/etc/bitacora/local-auth.key"
	localAuthFileMode       os.FileMode = 0o600
	localAuthSaltBytes                  = 16
	localAuthKeyBytes                   = 32
	localAuthRecoveryCount              = 10
	localAuthRecoveryBytes              = 16
	localAuthLockout                    = 15 * time.Minute
	localAuthMaxFailures                = 5
	// localAuthGlobalMaxFailures deliberately exceeds the known-peer lockout
	// threshold. It detects distributed guessing without letting an untrusted
	// peer lock the operator out before credentials are checked.
	localAuthGlobalMaxFailures = 20
	localAuthGlobalMaxDelay    = 5 * time.Minute
	totpPeriod                 = 30 * time.Second
)

var (
	ErrLocalAuthNotConfigured  = errors.New("local authentication is not configured")
	ErrLocalAuthNotInitialized = errors.New("local authentication is not initialized")
	ErrLocalAuthDisabled       = errors.New("local authentication is disabled")
	ErrLocalAuthLocked         = errors.New("local authentication is temporarily locked")
	ErrLocalAuthThrottled      = errors.New("local authentication is temporarily throttled")
	ErrInvalidLocalCredentials = errors.New("invalid local credentials")
	codePattern                = regexp.MustCompile(`^[0-9]{6}$`)
	totpEncoding               = base32.StdEncoding.WithPadding(base32.NoPadding)
)

// LocalStore owns the only persistent local credential. Its mutex makes every
// mutation (including consuming a recovery code) a single read-modify-write
// transaction; writeState replaces the file atomically.
type LocalStore struct {
	path    string
	keyPath string
	// required records the operator's explicit switch. It is set once, at
	// construction, and never mutated, so it needs no lock.
	required bool
	mu       sync.Mutex
	now      func() time.Time
}

type credentialStatus struct {
	readable   bool
	disabled   bool
	generation uint64
}

// currentStatus reports the credential's enabled state and generation without
// taking s.mu, which a login holds for its whole 64 MiB Argon2id: panel
// requests must never queue behind it. It deliberately caches nothing. The
// file is about a kilobyte, so reading it on every call is cheap, while any
// cache keyed on size or mtime can serve a stale generation after a same-size
// rewrite within the timestamp granularity, letting a revoked session survive
// `recover` or a rotation. readState re-checks the 0600 mode on every call,
// and writes replace the file by atomic rename, so an unlocked reader never
// sees a partial file. Any unreadable state is "not enabled": the fail-closed
// answer.
func (s *LocalStore) currentStatus() credentialStatus {
	state, err := s.readState()
	if err != nil {
		return credentialStatus{}
	}
	return credentialStatus{readable: true, disabled: state.Disabled, generation: state.SessionGeneration}
}

type localAuthState struct {
	Version int `json:"version"`
	// Username is the free login attribute of ADR-0025, set by the web
	// setup. It is never the audit subject (that stays local:operator) and
	// it is empty for a credential created by `auth local init`, which then
	// signs in without one.
	Username          string          `json:"username,omitempty"`
	Password          passwordHash    `json:"password"`
	TOTP              encryptedSecret `json:"totp"`
	Recovery          []passwordHash  `json:"recovery_codes"`
	Failures          int             `json:"failures"`
	FailureIP         string          `json:"failure_ip,omitempty"`
	GlobalFailures    int             `json:"global_failures,omitempty"`
	GlobalDelayUntil  time.Time       `json:"global_delay_until,omitempty"`
	LastSuccessIP     string          `json:"last_success_ip,omitempty"`
	LockedUntil       time.Time       `json:"locked_until,omitempty"`
	SessionGeneration uint64          `json:"session_generation"`
	Disabled          bool            `json:"disabled,omitempty"`
	// LastTOTPStep is the RFC 6238 time step of the last accepted TOTP code
	// (ADR-0035 §13). A code is accepted only for a later step, so a code
	// cannot be used twice nor after a newer one. Zero means none yet: a
	// file written by an older binary simply has no memory to enforce.
	LastTOTPStep uint64 `json:"last_totp_step,omitempty"`
}

type passwordHash struct {
	Salt string `json:"salt"`
	Hash string `json:"hash"`
}

type encryptedSecret struct {
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// NewLocalStore supplies a store rooted at explicit paths. It is intended for
// production wiring and tests; no passwords or secrets are accepted here.
func NewLocalStore(path, keyPath string) *LocalStore {
	return &LocalStore{path: path, keyPath: keyPath, now: time.Now}
}

// OpenLocalStore opens an initialized store. Absence of both files is the
// supported disabled-by-default state; a partial credential is a boot error.
func OpenLocalStore(path, keyPath string) (*LocalStore, error) {
	_, stateErr := os.Stat(path)
	_, keyErr := os.Stat(keyPath)
	if errors.Is(stateErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist) {
		return nil, nil
	}
	if stateErr != nil {
		return nil, fmt.Errorf("checking local authentication state: %w", stateErr)
	}
	if keyErr != nil {
		return nil, fmt.Errorf("checking local authentication key: %w", keyErr)
	}
	store := NewLocalStore(path, keyPath)
	if _, err := store.readState(); err != nil {
		return nil, err
	}
	key, err := store.readKey()
	if err != nil {
		return nil, err
	}
	zero(key)
	return store, nil
}

// LoadLocalStore resolves the operator's configuration into the store the hub
// should run with.
//
// A configured local source produces a store even when the credential does not
// exist yet. Returning nil there would leave the human boundary entirely
// disabled until someone remembered to run the CLI, and the hub would hand its
// dashboard to whoever reached the origin first — the exact hole ADR-0023
// exists to close. An unconfigured hub with an initialized credential still
// activates, so installations that predate this switch keep working.
func LoadLocalStore(cfg LocalConfig) (*LocalStore, error) {
	path, keyPath := cfg.StatePath(), cfg.KeyStatePath()
	store, err := OpenLocalStore(path, keyPath)
	if err != nil {
		return nil, err
	}
	if store != nil {
		store.required = cfg.Required
		return store, nil
	}
	if !cfg.Required {
		return nil, nil
	}
	store = NewLocalStore(path, keyPath)
	store.required = true
	return store, nil
}

// IsRequired reports whether the operator switched the local source on. Unlike
// IsEnabled it stays true while the credential is still uninitialized, which
// is what keeps the hub from serving itself anonymously during that window.
func (s *LocalStore) IsRequired() bool {
	return s != nil && s.required
}

// PendingInitialization reports the window between switching the local source
// on and running `bitacora-hub auth local init`. During it the boundary denies
// everyone: ADR-0023 keeps credential creation on the server's TTY, so there
// is no request a first visitor can make to claim the operator account.
func (s *LocalStore) PendingInitialization() bool {
	if !s.IsRequired() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.readState()
	return errors.Is(err, ErrLocalAuthNotInitialized)
}

func (s *LocalStore) IsEnabled() bool {
	if s == nil {
		return false
	}
	status := s.currentStatus()
	return status.readable && !status.disabled
}

// Initialize creates the encryption key and the credential. The returned
// secret and recovery codes are the only plaintext copies this package emits.
func (s *LocalStore) Initialize(password string) (plaintextSecret string, recoveryCodes []string, err error) {
	if s == nil {
		return "", nil, errors.New("local authentication store is nil")
	}
	if password == "" {
		return "", nil, errors.New("password must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, path := range []string{s.path, s.keyPath} {
		if _, err := os.Stat(path); err == nil {
			return "", nil, errors.New("local authentication is already initialized or incomplete")
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("checking local authentication files: %w", err)
		}
	}
	var created []string
	defer func() {
		if err == nil {
			return
		}
		var cleanupErrs []error
		for _, path := range created {
			if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				cleanupErrs = append(cleanupErrs, removeErr)
			}
		}
		if len(cleanupErrs) > 0 {
			err = fmt.Errorf("%w; initialization may be incomplete; remove %q and %q before retrying: %w", err, s.path, s.keyPath, errors.Join(cleanupErrs...))
		}
	}()
	key, err := randomBytes(localAuthKeyBytes)
	if err != nil {
		return "", nil, err
	}
	defer zero(key)
	created = append(created, s.keyPath)
	if err := writePrivateFile(s.keyPath, key); err != nil {
		return "", nil, fmt.Errorf("writing local authentication key: %w", err)
	}
	secret, recovery, err := s.newSecondFactor(key)
	if err != nil {
		return "", nil, err
	}
	passwordRecord, err := hashSecret([]byte(password))
	if err != nil {
		return "", nil, err
	}
	state := localAuthState{Version: 1, Password: passwordRecord, TOTP: secret.encryptedSecret, Recovery: recovery.hashes, SessionGeneration: 1}
	created = append(created, s.path)
	if err := s.writeState(state); err != nil {
		return "", nil, err
	}
	return secret.plaintext, recovery.plaintext, nil
}

// RotatePassword replaces the password and invalidates all local sessions.
func (s *LocalStore) RotatePassword(password string) error {
	if password == "" {
		return errors.New("password must not be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return err
	}
	record, err := hashSecret([]byte(password))
	if err != nil {
		return err
	}
	state.Password = record
	state.Failures, state.LockedUntil = 0, time.Time{}
	state.SessionGeneration++
	return s.writeState(state)
}

// RotateTOTP creates a replacement TOTP secret and recovery set.
func (s *LocalStore) RotateTOTP() (string, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return "", nil, err
	}
	key, err := s.readKey()
	if err != nil {
		return "", nil, err
	}
	defer zero(key)
	secret, recovery, err := s.newSecondFactor(key)
	if err != nil {
		return "", nil, err
	}
	state.TOTP, state.Recovery = secret.encryptedSecret, recovery.hashes
	// The remembered step belonged to the replaced secret.
	state.LastTOTPStep = 0
	state.Failures, state.LockedUntil = 0, time.Time{}
	state.SessionGeneration++
	if err := s.writeState(state); err != nil {
		return "", nil, err
	}
	return secret.plaintext, recovery.plaintext, nil
}

// RegenerateRecoveryCodes replaces every prior code and invalidates sessions.
func (s *LocalStore) RegenerateRecoveryCodes() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return nil, err
	}
	recovery, err := newRecoveryCodes()
	if err != nil {
		return nil, err
	}
	state.Recovery = recovery.hashes
	state.SessionGeneration++
	if err := s.writeState(state); err != nil {
		return nil, err
	}
	return recovery.plaintext, nil
}

// Disable leaves a generation marker on disk so all live local sessions are
// rejected immediately and the source cannot be silently re-enabled.
func (s *LocalStore) Disable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return err
	}
	state.Disabled = true
	state.SessionGeneration++
	return s.writeState(state)
}

// VerifyPassword verifies the current local password for a TTY-only
// credential-management command. It deliberately does not create a session or
// consume a second factor: local administrative access is the recovery path
// ADR-0023 reserves for rotating an otherwise inaccessible credential.
func (s *LocalStore) VerifyPassword(password string) error {
	if s == nil {
		return ErrLocalAuthNotConfigured
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return err
	}
	if state.Disabled {
		return ErrLocalAuthDisabled
	}
	ok, err := verifySecret(state.Password, []byte(password))
	if err != nil {
		return err
	}
	if !ok {
		return ErrInvalidLocalCredentials
	}
	return nil
}

// Authenticate verifies password plus TOTP or one recovery code. Failed
// attempts and lockout are persisted before the error returns.
func (s *LocalStore) Authenticate(password, factor string) (uint64, error) {
	return s.AuthenticateFromIP(password, factor, "")
}

// AuthenticateFromIP verifies the local credential and records the peer that
// made the attempt. Once a successful peer is known, failures from another
// peer do not advance the persisted subject lockout. The HTTP per-IP limiter
// still throttles those attempts; this policy prevents a remote peer from
// extending the operator's own lockout window.
func (s *LocalStore) AuthenticateFromIP(password, factor, clientIP string) (uint64, error) {
	return s.AuthenticateUserFromIP("", password, factor, clientIP)
}

// AuthenticateUserFromIP is AuthenticateFromIP plus the ADR-0025 username. A
// credential that has a username requires it to match; a mismatch is an
// ordinary failed attempt that counts towards the lockout, indistinguishable
// from a wrong password. A credential without one ignores the field.
func (s *LocalStore) AuthenticateUserFromIP(username, password, factor, clientIP string) (uint64, error) {
	if s == nil {
		return 0, ErrLocalAuthNotConfigured
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return 0, err
	}
	if state.Disabled {
		return 0, ErrLocalAuthDisabled
	}
	now := s.now().UTC()
	if now.Before(state.LockedUntil) {
		return 0, ErrLocalAuthLocked
	}
	validPassword, err := verifySecret(state.Password, []byte(password))
	if err != nil {
		return 0, err
	}
	if state.Username != "" && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(state.Username)) != 1 {
		validPassword = false
	}
	validFactor := false
	usedRecovery := -1
	var totpStep uint64
	if validPassword {
		key, err := s.readKey()
		if err != nil {
			return 0, err
		}
		defer zero(key)
		secret, err := decryptSecret(key, state.TOTP)
		if err != nil {
			return 0, err
		}
		totpStep, validFactor = acceptTOTP(secret, factor, now, state.LastTOTPStep)
		zero(secret)
		if !validFactor {
			for i, record := range state.Recovery {
				ok, err := verifySecret(record, []byte(factor))
				if err != nil {
					return 0, err
				}
				if ok {
					validFactor, usedRecovery = true, i
					break
				}
			}
		}
	}
	if !validPassword || !validFactor {
		state.GlobalFailures++
		globallyThrottled := false
		if state.GlobalFailures >= localAuthGlobalMaxFailures {
			// This is intentionally evaluated after checking the credentials. A
			// valid login can always clear the distributed-failure penalty, so a
			// remote attacker cannot turn it into an account lockout DoS.
			excess := state.GlobalFailures - localAuthGlobalMaxFailures
			delay := time.Second << min(excess, 8)
			if delay > localAuthGlobalMaxDelay {
				delay = localAuthGlobalMaxDelay
			}
			state.GlobalDelayUntil = now.Add(delay)
			globallyThrottled = true
		}
		if clientIP == "" || state.LastSuccessIP == "" || clientIP == state.LastSuccessIP {
			if state.FailureIP != clientIP {
				state.Failures = 0
				state.FailureIP = clientIP
			}
			state.Failures++
			if state.Failures >= localAuthMaxFailures {
				state.LockedUntil = now.Add(localAuthLockout)
			}
		}
		if err := s.writeState(state); err != nil {
			return 0, err
		}
		if globallyThrottled {
			return 0, ErrLocalAuthThrottled
		}
		return 0, ErrInvalidLocalCredentials
	}
	if usedRecovery >= 0 {
		state.Recovery = append(state.Recovery[:usedRecovery], state.Recovery[usedRecovery+1:]...)
	} else {
		// Persisted in the same write, under the same mutex, as the reset
		// of the failure counters: two concurrent submissions of one code
		// are serialised here and only the first can see an older step.
		state.LastTOTPStep = totpStep
	}
	state.Failures, state.FailureIP, state.LockedUntil = 0, "", time.Time{}
	state.GlobalFailures, state.GlobalDelayUntil = 0, time.Time{}
	if clientIP != "" {
		state.LastSuccessIP = clientIP
	}
	if err := s.writeState(state); err != nil {
		return 0, err
	}
	return state.SessionGeneration, nil
}

// GlobalDelayUntil reports the retry delay assigned to distributed failed
// attempts. It is advisory for failed logins only: a valid credential remains
// usable so an external peer cannot deny the operator access.
func (s *LocalStore) GlobalDelayUntil() (time.Time, error) {
	if s == nil {
		return time.Time{}, ErrLocalAuthNotConfigured
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return time.Time{}, err
	}
	return state.GlobalDelayUntil, nil
}

// LockedUntil reports the current local lockout without revealing anything
// about the supplied credentials. It exists so the login boundary can give a
// legitimate operator a useful recovery message after the deliberate
// five-attempt lockout.
func (s *LocalStore) LockedUntil() (time.Time, error) {
	if s == nil {
		return time.Time{}, ErrLocalAuthNotConfigured
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.readState()
	if err != nil {
		return time.Time{}, err
	}
	if s.now().UTC().Before(state.LockedUntil) {
		return state.LockedUntil.UTC(), nil
	}
	return time.Time{}, nil
}

func (s *LocalStore) generationValid(generation uint64) bool {
	if s == nil {
		return false
	}
	status := s.currentStatus()
	return status.readable && !status.disabled && status.generation == generation
}

type generatedSecondFactor struct {
	encryptedSecret
	plaintext string
}
type generatedRecovery struct {
	hashes    []passwordHash
	plaintext []string
}

func (s *LocalStore) newSecondFactor(key []byte) (generatedSecondFactor, generatedRecovery, error) {
	secret, err := randomBytes(20)
	if err != nil {
		return generatedSecondFactor{}, generatedRecovery{}, err
	}
	encoded := totpEncoding.EncodeToString(secret)
	encrypted, err := encryptSecret(key, secret)
	zero(secret)
	if err != nil {
		return generatedSecondFactor{}, generatedRecovery{}, err
	}
	recovery, err := newRecoveryCodes()
	if err != nil {
		return generatedSecondFactor{}, generatedRecovery{}, err
	}
	return generatedSecondFactor{encryptedSecret: encrypted, plaintext: encoded}, recovery, nil
}

func newRecoveryCodes() (generatedRecovery, error) {
	result := generatedRecovery{hashes: make([]passwordHash, 0, localAuthRecoveryCount), plaintext: make([]string, 0, localAuthRecoveryCount)}
	for range localAuthRecoveryCount {
		value, err := randomBytes(localAuthRecoveryBytes)
		if err != nil {
			return generatedRecovery{}, err
		}
		encoded := base64.RawURLEncoding.EncodeToString(value)
		zero(value)
		hash, err := hashSecret([]byte(encoded))
		if err != nil {
			return generatedRecovery{}, err
		}
		result.hashes, result.plaintext = append(result.hashes, hash), append(result.plaintext, encoded)
	}
	return result, nil
}

func hashSecret(secret []byte) (passwordHash, error) {
	salt, err := randomBytes(localAuthSaltBytes)
	if err != nil {
		return passwordHash{}, err
	}
	cost := currentArgon2Cost()
	hash := argon2.IDKey(secret, salt, cost.time, cost.memoryKiB, cost.threads, localAuthKeyBytes)
	result := passwordHash{Salt: base64.RawStdEncoding.EncodeToString(salt), Hash: base64.RawStdEncoding.EncodeToString(hash)}
	zero(salt)
	zero(hash)
	return result, nil
}

func verifySecret(record passwordHash, secret []byte) (bool, error) {
	salt, err := base64.RawStdEncoding.DecodeString(record.Salt)
	if err != nil || len(salt) != localAuthSaltBytes {
		return false, errors.New("invalid local authentication salt")
	}
	expected, err := base64.RawStdEncoding.DecodeString(record.Hash)
	if err != nil || len(expected) != localAuthKeyBytes {
		return false, errors.New("invalid local authentication hash")
	}
	cost := currentArgon2Cost()
	actual := argon2.IDKey(secret, salt, cost.time, cost.memoryKiB, cost.threads, localAuthKeyBytes)
	ok := subtle.ConstantTimeCompare(actual, expected) == 1
	zero(salt)
	zero(expected)
	zero(actual)
	return ok, nil
}

func encryptSecret(key, secret []byte) (encryptedSecret, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return encryptedSecret{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return encryptedSecret{}, err
	}
	nonce, err := randomBytes(gcm.NonceSize())
	if err != nil {
		return encryptedSecret{}, err
	}
	ciphertext := gcm.Seal(nil, nonce, secret, nil)
	result := encryptedSecret{Nonce: base64.RawStdEncoding.EncodeToString(nonce), Ciphertext: base64.RawStdEncoding.EncodeToString(ciphertext)}
	zero(nonce)
	zero(ciphertext)
	return result, nil
}

func decryptSecret(key []byte, encrypted encryptedSecret) ([]byte, error) {
	nonce, err := base64.RawStdEncoding.DecodeString(encrypted.Nonce)
	if err != nil {
		return nil, errors.New("invalid local authentication nonce")
	}
	ciphertext, err := base64.RawStdEncoding.DecodeString(encrypted.Ciphertext)
	if err != nil {
		return nil, errors.New("invalid local authentication ciphertext")
	}
	defer zero(nonce)
	defer zero(ciphertext)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, errors.New("invalid local authentication nonce")
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("decrypting local authentication secret")
	}
	return plain, nil
}

// acceptTOTP checks a code against the ±1 step window and returns the step it
// belongs to. Only steps strictly later than after are accepted (ADR-0035
// §13): a code already used, or one older than a code already used, fails
// exactly like a wrong code. All three candidates are always computed so the
// work does not depend on which one matches.
func acceptTOTP(secret []byte, value string, now time.Time, after uint64) (uint64, bool) {
	if !codePattern.MatchString(value) {
		return 0, false
	}
	var accepted uint64
	for _, offset := range []int64{-1, 0, 1} {
		counter := uint64(now.Unix()/int64(totpPeriod.Seconds()) + offset)
		var message [8]byte
		binary.BigEndian.PutUint64(message[:], counter)
		mac := hmac.New(sha1.New, secret)
		_, _ = mac.Write(message[:])
		sum := mac.Sum(nil)
		offset := sum[len(sum)-1] & 0x0f
		code := (uint32(sum[offset]&0x7f)<<24 | uint32(sum[offset+1])<<16 | uint32(sum[offset+2])<<8 | uint32(sum[offset+3])) % 1_000_000
		candidate := fmt.Sprintf("%06d", code)
		zero(sum)
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(value)) == 1 && counter > after && counter > accepted {
			accepted = counter
		}
	}
	return accepted, accepted != 0
}

func (s *LocalStore) readState() (localAuthState, error) {
	if err := requirePrivateFile(s.path); err != nil {
		return localAuthState{}, err
	}
	bytes, err := os.ReadFile(s.path)
	if err != nil {
		return localAuthState{}, fmt.Errorf("reading local authentication state: %w", err)
	}
	var state localAuthState
	if err := json.Unmarshal(bytes, &state); err != nil {
		return localAuthState{}, fmt.Errorf("decoding local authentication state: %w", err)
	}
	if state.Version != 1 || len(state.Recovery) > localAuthRecoveryCount || state.Password.Salt == "" || state.TOTP.Nonce == "" {
		return localAuthState{}, errors.New("invalid local authentication state")
	}
	return state, nil
}

func (s *LocalStore) writeState(state localAuthState) error {
	bytes, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writePrivateFile(s.path, append(bytes, '\n'))
}

func (s *LocalStore) readKey() ([]byte, error) {
	if err := requirePrivateFile(s.keyPath); err != nil {
		return nil, err
	}
	key, err := os.ReadFile(s.keyPath)
	if err != nil {
		return nil, fmt.Errorf("reading local authentication key: %w", err)
	}
	if len(key) != localAuthKeyBytes {
		zero(key)
		return nil, errors.New("invalid local authentication key")
	}
	return key, nil
}

func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".local-auth-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(localAuthFileMode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return os.Chmod(path, localAuthFileMode)
}

func requirePrivateFile(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Distinguished from any other stat failure so the login boundary can
		// say "nobody has run auth local init yet" instead of answering 500,
		// which reads as a hub defect rather than a pending setup step.
		return fmt.Errorf("%w: %s is missing", ErrLocalAuthNotInitialized, path)
	}
	if err != nil {
		return fmt.Errorf("checking local authentication file: %w", err)
	}
	if info.Mode().Perm() != localAuthFileMode {
		return fmt.Errorf("local authentication file %s must have mode %04o", path, localAuthFileMode)
	}
	return nil
}

func randomBytes(size int) ([]byte, error) {
	bytes := make([]byte, size)
	_, err := io.ReadFull(rand.Reader, bytes)
	return bytes, err
}
func zero(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
