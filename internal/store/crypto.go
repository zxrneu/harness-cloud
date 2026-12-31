package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	encryptedValuePrefix = "enc:v1:"
	masterKeyFilename    = ".harness-master.key"
	storeKDFSalt         = "harness-cloud:store-aes256gcm:v1:pbkdf2"
	storeKDFIterations   = 210_000
)

// ErrInvalidCiphertext indicates a stored secret ciphertext failed prefix validation or AES-GCM authentication.
var ErrInvalidCiphertext = errors.New("store: failed to authenticate or decrypt secret ciphertext")

func deriveLegacyStoreKey(secret string) [32]byte {
	return sha256.Sum256([]byte("harness-cloud:store-aes256gcm:v1:" + secret))
}

func deriveStoreKey(secret string) [32]byte {
	var out [32]byte
	derived, err := pbkdf2.Key(sha256.New, secret, []byte(storeKDFSalt), storeKDFIterations, len(out))
	if err != nil {
		// Unreachable for valid sha256 + 32-byte keyLen, fallback safely if ever triggered.
		return deriveLegacyStoreKey(secret)
	}
	copy(out[:], derived)
	return out
}

func llmProviderAAD(providerID string) string {
	return "llm_providers:v1:" + providerID
}

func sandboxTokenAAD(sandboxID string) string {
	return "sandboxes:v1:" + sandboxID
}

func tenantSecretAAD(tenantID string, kind TenantSecretKind, name string) string {
	return "tenant_secrets:v1:" + tenantID + "\x00" + string(kind) + "\x00" + name
}

func loadOrCreateMasterKey(dbPath, dir string) ([32]byte, *[32]byte, error) {
	var zero [32]byte
	if envKey := strings.TrimSpace(os.Getenv("HARNESS_CLOUD_MASTER_KEY")); envKey != "" {
		legacy := deriveLegacyStoreKey(envKey)
		return deriveStoreKey(envKey), &legacy, nil
	}
	trimmedPath := strings.TrimSpace(dbPath)
	if trimmedPath == ":memory:" || strings.HasPrefix(trimmedPath, "file::memory:") {
		var ephemeral [32]byte
		if _, err := rand.Read(ephemeral[:]); err != nil {
			return zero, nil, fmt.Errorf("store: generate ephemeral memory key: %w", err)
		}
		return ephemeral, nil, nil
	}

	keyPath := filepath.Join(dir, masterKeyFilename)
	readExisting := func() ([32]byte, error) {
		info, err := os.Lstat(keyPath)
		if err != nil {
			return zero, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return zero, fmt.Errorf("store: master key path %q must not be a symlink", keyPath)
		}
		f, err := os.OpenFile(keyPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return zero, err
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, 256))
		if err != nil {
			return zero, err
		}
		return parseMasterKeyBytes(raw)
	}

	if key, err := readExisting(); err == nil {
		_ = os.Chmod(keyPath, 0o600)
		return key, nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, nil, fmt.Errorf("store: read master key: %w", err)
	}

	var generated [32]byte
	if _, err := rand.Read(generated[:]); err != nil {
		return zero, nil, fmt.Errorf("store: generate master key: %w", err)
	}
	encoded := hex.EncodeToString(generated[:]) + "\n"

	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			k, rErr := readExisting()
			return k, nil, rErr
		}
		return zero, nil, fmt.Errorf("store: create master key: %w", err)
	}
	_, writeErr := f.WriteString(encoded)
	_ = f.Chmod(0o600)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(keyPath)
		return zero, nil, fmt.Errorf("store: write master key: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(keyPath)
		return zero, nil, fmt.Errorf("store: close master key: %w", closeErr)
	}
	return generated, nil, nil
}

func parseMasterKeyBytes(raw []byte) ([32]byte, error) {
	var out [32]byte
	if len(raw) == 32 {
		copy(out[:], raw)
		return out, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 64 {
		decoded, err := hex.DecodeString(trimmed)
		if err == nil && len(decoded) == 32 {
			copy(out[:], decoded)
			return out, nil
		}
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil && len(decoded) == 32 {
		copy(out[:], decoded)
		return out, nil
	}
	return out, errors.New("store: invalid master key length")
}

// SetEncryptionKey overrides the Store's at-rest AES-256-GCM key using PBKDF2-HMAC-SHA256
// while keeping a read-only legacy SHA-256 fallback for migrating pre-existing enc:v1: rows.
func (s *Store) SetEncryptionKey(rawSecret string) {
	derived := deriveStoreKey(rawSecret)
	legacy := deriveLegacyStoreKey(rawSecret)
	s.encKeyMu.Lock()
	s.encKey = derived
	s.legacyEncKey = &legacy
	s.encKeyMu.Unlock()
}

func (s *Store) encryptionKeys() ([32]byte, *[32]byte) {
	s.encKeyMu.RLock()
	k := s.encKey
	var legacyCopy *[32]byte
	if s.legacyEncKey != nil {
		lk := *s.legacyEncKey
		legacyCopy = &lk
	}
	s.encKeyMu.RUnlock()
	return k, legacyCopy
}

func (s *Store) encryptSecret(aad, plaintext string) (string, error) {
	key, _ := s.encryptionKeys()
	return encryptSecretWithKey(key, aad, plaintext)
}

func (s *Store) decryptSecretStrict(aad, stored string) (string, error) {
	key, legacyKey := s.encryptionKeys()
	plain, err := decryptSecretStrictWithKey(key, aad, stored)
	if err == nil {
		return plain, nil
	}
	if errors.Is(err, ErrInvalidCiphertext) && legacyKey != nil {
		if legacyPlain, lErr := decryptSecretStrictWithKey(*legacyKey, aad, stored); lErr == nil {
			slog.Warn("store: decrypted secret with legacy SHA-256 derived master key; re-save record to migrate to PBKDF2", "aad", aad)
			return legacyPlain, nil
		}
	}
	return "", err
}

func (s *Store) decryptSecretAllowLegacy(aad, stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if strings.HasPrefix(stored, encryptedValuePrefix) {
		return s.decryptSecretStrict(aad, stored)
	}
	slog.Warn("store: decrypted legacy plaintext secret without AES-256-GCM envelope; re-save record to encrypt at rest", "aad", aad)
	return stored, nil
}

func encryptSecretWithKey(key [32]byte, aad, plaintext string) (string, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", fmt.Errorf("store: init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("store: init aes-gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("store: generate gcm nonce: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), []byte(aad))
	return encryptedValuePrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func decryptSecretStrictWithKey(key [32]byte, aad, stored string) (string, error) {
	if !strings.HasPrefix(stored, encryptedValuePrefix) {
		return "", ErrInvalidCiphertext
	}
	encoded := strings.TrimPrefix(stored, encryptedValuePrefix)
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base64 payload", ErrInvalidCiphertext)
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", fmt.Errorf("store: init aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("store: init aes-gcm: %w", err)
	}
	nonceSize := gcm.NonceSize()
	if len(sealed) < nonceSize+gcm.Overhead() {
		return "", fmt.Errorf("%w: ciphertext too short", ErrInvalidCiphertext)
	}
	nonce := sealed[:nonceSize]
	ciphertext := sealed[nonceSize:]
	plain, err := gcm.Open(nil, nonce, ciphertext, []byte(aad))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidCiphertext, err)
	}
	return string(plain), nil
}
