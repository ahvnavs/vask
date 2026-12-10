package vault

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	ModeKeyfile    = "keyfile"
	ModePassphrase = "passphrase"

	vaultFileName   = "secrets.vault"
	keyfileFileName = "vault.key"

	keySize  = chacha20poly1305.KeySize // 32 bytes
	saltSize = 16

	// RFC 9106 Argon2id parameters specified for vask.
	argonTime    uint32 = 3
	argonMemory  uint32 = 64 * 1024
	argonThreads uint8  = 4
)

var (
	ErrVaultLocked       = errors.New("vault is locked")
	ErrInvalidPassphrase = errors.New("invalid vault passphrase")
	ErrVaultCorrupt      = errors.New("corrupt vault file")
)

type kdfParams struct {
	Algo      string `json:"algo"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memoryKiB"`
	Threads   uint8  `json:"threads"`
	SaltB64   string `json:"saltB64"`
}

type vaultEnvelope struct {
	Version       int        `json:"version"`
	Mode          string     `json:"mode"`
	KDF           *kdfParams `json:"kdf,omitempty"`
	NonceB64      string     `json:"nonceB64"`
	CiphertextB64 string     `json:"ciphertextB64"`
}

type vaultPlaintext struct {
	Secrets map[string]string `json:"secrets"`
}

// Status describes the current vault state without exposing any secret values.
type Status struct {
	Locked              bool     `json:"locked"`
	Mode                string   `json:"mode"`
	ConfiguredProviders []string `json:"configuredProviders"`
}

// Vault is a keyring-free XChaCha20-Poly1305 encrypted secret store.
type Vault struct {
	mu        sync.RWMutex
	configDir string
	mode      string
	locked    bool
	key       []byte
	secrets   map[string]string
	redactor  *Redactor
}

// Open initializes or loads the vault from configDir.
// On a fresh directory, it auto-generates a 0600 32-byte keyfile and initializes an empty vault.
// If VASK_VAULT_PASSPHRASE is present in the environment, it is read once and scrubbed immediately.
func Open(configDir string, redactor *Redactor) (*Vault, error) {
	if configDir == "" {
		return nil, errors.New("vault configDir must not be empty")
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create vault dir %q: %w", configDir, err)
	}
	// Ensure existing directory also enforces 0700 permissions.
	if err := os.Chmod(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod vault dir %q: %w", configDir, err)
	}

	if redactor == nil {
		redactor = NewRedactor()
	}

	envPass, hasEnvPass := os.LookupEnv("VASK_VAULT_PASSPHRASE")
	if hasEnvPass {
		_ = os.Unsetenv("VASK_VAULT_PASSPHRASE")
		redactor.Track(envPass)
	}

	v := &Vault{
		configDir: configDir,
		secrets:   make(map[string]string),
		redactor:  redactor,
	}

	vaultPath := filepath.Join(configDir, vaultFileName)
	raw, err := os.ReadFile(vaultPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := v.initKeyfileVault(); err != nil {
			return nil, err
		}
		return v, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read vault: %w", err)
	}

	var env vaultEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrVaultCorrupt, err)
	}
	if env.Version != 1 {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrVaultCorrupt, env.Version)
	}

	switch env.Mode {
	case ModeKeyfile:
		v.mode = ModeKeyfile
		if err := v.unlockWithKeyfile(&env); err != nil {
			return nil, err
		}
		return v, nil
	case ModePassphrase:
		if _, err := passphraseSalt(&env); err != nil {
			return nil, err
		}
		v.mode = ModePassphrase
		v.locked = true
		if hasEnvPass && envPass != "" {
			if err := v.unlockWithPassphrase(&env, envPass); err != nil {
				return nil, err
			}
		}
		return v, nil
	default:
		return nil, fmt.Errorf("%w: unknown mode %q", ErrVaultCorrupt, env.Mode)
	}
}

// Redactor returns the vault's associated Redactor.
func (v *Vault) Redactor() *Redactor {
	return v.redactor
}

// Status returns the current lock/mode state without revealing secret values.
func (v *Vault) Status() Status {
	v.mu.RLock()
	defer v.mu.RUnlock()

	providers := make([]string, 0)
	if !v.locked {
		for k := range v.secrets {
			providers = append(providers, k)
		}
		sort.Strings(providers)
	}
	return Status{
		Locked:              v.locked,
		Mode:                v.mode,
		ConfiguredProviders: providers,
	}
}

// Set stores or overwrites a secret value and atomically persists secrets.vault.
func (v *Vault) Set(key, value string) error {
	if key == "" {
		return errors.New("secret key must not be empty")
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if v.locked || len(v.key) != keySize {
		return ErrVaultLocked
	}

	prev, hadPrev := v.secrets[key]
	v.secrets[key] = value
	if err := v.persistLocked(); err != nil {
		if hadPrev {
			v.secrets[key] = prev
		} else {
			delete(v.secrets, key)
		}
		return err
	}
	v.redactor.Track(value)
	return nil
}

// Get retrieves a decrypted secret from memory.
func (v *Vault) Get(key string) (string, bool, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	if v.locked {
		return "", false, ErrVaultLocked
	}
	val, ok := v.secrets[key]
	return val, ok, nil
}

// Lock seals the vault. When passphrase is non-empty, it converts/re-keys the vault to
// Argon2id passphrase mode (removing any local keyfile) and clears in-memory secrets.
// When passphrase is empty, it clears in-memory keys and marks the vault locked.
func (v *Vault) Lock(passphrase string) (Status, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if passphrase != "" {
		if v.locked || len(v.key) != keySize {
			return Status{}, ErrVaultLocked
		}
		v.redactor.Track(passphrase)

		salt := make([]byte, saltSize)
		if _, err := rand.Read(salt); err != nil {
			return Status{}, fmt.Errorf("generate salt: %w", err)
		}
		derived := argon2.IDKey([]byte(passphrase), salt, argonTime, argonMemory, argonThreads, keySize)
		defer zeroBytes(derived)

		env, err := sealEnvelope(derived, ModePassphrase, &kdfParams{
			Algo:      "argon2id",
			Time:      argonTime,
			MemoryKiB: argonMemory,
			Threads:   argonThreads,
			SaltB64:   base64.StdEncoding.EncodeToString(salt),
		}, v.secrets)
		if err != nil {
			return Status{}, err
		}
		if err := writeEnvelopeAtomic(filepath.Join(v.configDir, vaultFileName), env); err != nil {
			return Status{}, err
		}
		removeKeyfileBestEffort(filepath.Join(v.configDir, keyfileFileName))
		v.mode = ModePassphrase
	}

	v.clearMemoryLocked()
	v.locked = true
	return Status{
		Locked:              true,
		Mode:                v.mode,
		ConfiguredProviders: []string{},
	}, nil
}

// Unlock decrypts secrets.vault into memory using the supplied passphrase (in passphrase mode)
// or the local keyfile (in keyfile mode).
func (v *Vault) Unlock(passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if !v.locked {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(v.configDir, vaultFileName))
	if err != nil {
		return fmt.Errorf("read vault: %w", err)
	}
	var env vaultEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("%w: %v", ErrVaultCorrupt, err)
	}

	switch env.Mode {
	case ModeKeyfile:
		return v.unlockWithKeyfile(&env)
	case ModePassphrase:
		if passphrase == "" {
			return ErrInvalidPassphrase
		}
		v.redactor.Track(passphrase)
		return v.unlockWithPassphrase(&env, passphrase)
	default:
		return fmt.Errorf("%w: unknown mode %q", ErrVaultCorrupt, env.Mode)
	}
}

// Close zeroes cached key material and secret maps in memory.
func (v *Vault) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.clearMemoryLocked()
	v.locked = true
	return nil
}

func (v *Vault) initKeyfileVault() error {
	keyPath := filepath.Join(v.configDir, keyfileFileName)
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, keySize)
		if _, rerr := rand.Read(key); rerr != nil {
			return fmt.Errorf("generate vault keyfile: %w", rerr)
		}
		if werr := writeFileAtomic(keyPath, key, 0o600); werr != nil {
			zeroBytes(key)
			return fmt.Errorf("write vault keyfile: %w", werr)
		}
	} else if err != nil {
		return fmt.Errorf("read vault keyfile: %w", err)
	}
	if len(key) != keySize {
		zeroBytes(key)
		return fmt.Errorf("%w: keyfile length %d != %d", ErrVaultCorrupt, len(key), keySize)
	}

	v.mode = ModeKeyfile
	v.locked = false
	v.key = key
	v.secrets = make(map[string]string)

	return v.persistLocked()
}

func (v *Vault) unlockWithKeyfile(env *vaultEnvelope) error {
	keyPath := filepath.Join(v.configDir, keyfileFileName)
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("read vault keyfile: %w", err)
	}
	if len(key) != keySize {
		zeroBytes(key)
		return fmt.Errorf("%w: keyfile length %d != %d", ErrVaultCorrupt, len(key), keySize)
	}
	plain, err := openEnvelope(key, env)
	if err != nil {
		zeroBytes(key)
		return err
	}
	v.setUnlockedStateLocked(key, ModeKeyfile, plain.Secrets)
	return nil
}

func passphraseSalt(env *vaultEnvelope) ([]byte, error) {
	kdf := env.KDF
	if kdf == nil || kdf.Algo != "argon2id" || kdf.Time != argonTime ||
		kdf.MemoryKiB != argonMemory || kdf.Threads != argonThreads {
		return nil, fmt.Errorf("%w: invalid v1 Argon2id parameters", ErrVaultCorrupt)
	}
	salt, err := base64.StdEncoding.DecodeString(kdf.SaltB64)
	if err != nil || len(salt) != saltSize {
		return nil, fmt.Errorf("%w: invalid salt", ErrVaultCorrupt)
	}
	return salt, nil
}

func (v *Vault) unlockWithPassphrase(env *vaultEnvelope, passphrase string) error {
	salt, err := passphraseSalt(env)
	if err != nil {
		return err
	}
	key := argon2.IDKey([]byte(passphrase), salt, env.KDF.Time, env.KDF.MemoryKiB, env.KDF.Threads, keySize)
	plain, err := openEnvelope(key, env)
	if err != nil {
		zeroBytes(key)
		return ErrInvalidPassphrase
	}
	v.setUnlockedStateLocked(key, ModePassphrase, plain.Secrets)
	return nil
}

func (v *Vault) setUnlockedStateLocked(key []byte, mode string, secrets map[string]string) {
	v.clearMemoryLocked()
	v.key = key
	v.mode = mode
	v.locked = false
	if secrets == nil {
		secrets = make(map[string]string)
	}
	v.secrets = secrets
	for _, val := range secrets {
		v.redactor.Track(val)
	}
}

func (v *Vault) persistLocked() error {
	var kdf *kdfParams
	if v.mode == ModePassphrase {
		raw, err := os.ReadFile(filepath.Join(v.configDir, vaultFileName))
		if err != nil {
			return fmt.Errorf("read existing vault metadata: %w", err)
		}
		var existing vaultEnvelope
		if err := json.Unmarshal(raw, &existing); err != nil {
			return fmt.Errorf("%w: %v", ErrVaultCorrupt, err)
		}
		kdf = existing.KDF
	}

	env, err := sealEnvelope(v.key, v.mode, kdf, v.secrets)
	if err != nil {
		return err
	}
	return writeEnvelopeAtomic(filepath.Join(v.configDir, vaultFileName), env)
}

func (v *Vault) clearMemoryLocked() {
	zeroBytes(v.key)
	v.key = nil
	for k := range v.secrets {
		delete(v.secrets, k)
	}
}

func sealEnvelope(key []byte, mode string, kdf *kdfParams, secrets map[string]string) (*vaultEnvelope, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("init xchacha20poly1305: %w", err)
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	if secrets == nil {
		secrets = map[string]string{}
	}
	plainBytes, err := json.Marshal(vaultPlaintext{Secrets: secrets})
	if err != nil {
		return nil, err
	}
	defer zeroBytes(plainBytes)

	aad := []byte("vask-vault-v1:" + mode)
	ciphertext := aead.Seal(nil, nonce, plainBytes, aad)

	return &vaultEnvelope{
		Version:       1,
		Mode:          mode,
		KDF:           kdf,
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		CiphertextB64: base64.StdEncoding.EncodeToString(ciphertext),
	}, nil
}

func openEnvelope(key []byte, env *vaultEnvelope) (*vaultPlaintext, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("init xchacha20poly1305: %w", err)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.NonceB64)
	if err != nil || len(nonce) != chacha20poly1305.NonceSizeX {
		return nil, fmt.Errorf("%w: invalid nonce", ErrVaultCorrupt)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.CiphertextB64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrVaultCorrupt)
	}
	aad := []byte("vask-vault-v1:" + env.Mode)
	plainBytes, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt vault: %w", err)
	}
	defer zeroBytes(plainBytes)

	var plain vaultPlaintext
	if err := json.Unmarshal(plainBytes, &plain); err != nil {
		return nil, fmt.Errorf("%w: decode plaintext: %v", ErrVaultCorrupt, err)
	}
	return &plain, nil
}

func writeEnvelopeAtomic(path string, env *vaultEnvelope) error {
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-vask-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func removeKeyfileBestEffort(path string) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	if info.Size() > 0 && info.Size() <= 4096 {
		zeros := make([]byte, info.Size())
		_ = os.WriteFile(path, zeros, 0o600)
	}
	_ = os.Remove(path)
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
