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

func deriveStoreKey(secret string) [32]byte {
	var out [32]byte
	derived, err := pbkdf2.Key(sha256.New, secret, []byte(storeKDFSalt), storeKDFIterations, len(out))
	if err != nil {
		// Unreachable for valid sha256 + 32-byte keyLen, fallback safely if ever triggered.
		return sha256.Sum256([]byte("harness-cloud:store-aes256gcm:v1:" + secret))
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

func loadOrCreateMasterKey(dbPath, dir string) ([32]byte, error) {
	var zero [32]byte
	if envKey := strings.TrimSpace(os.Getenv("HARNESS_CLOUD_MASTER_KEY")); envKey != "" {
		return deriveStoreKey(envKey), nil
	}
	trimmedPath := strings.TrimSpace(dbPath)
	if trimmedPath == ":memory:" || strings.HasPrefix(trimmedPath, "file::memory:") {
		var ephemeral [32]byte
		if _, err := rand.Read(ephemeral[:]); err != nil {
			return zero, fmt.Errorf("store: generate ephemeral memory key: %w", err)
		}
		return ephemeral, nil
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
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, fmt.Errorf("store: read master key: %w", err)
	}

	var generated [32]byte
	if _, err := rand.Read(generated[:]); err != nil {
		return zero, fmt.Errorf("store: generate master key: %w", err)
	}
	encoded := hex.EncodeToString(generated[:]) + "\n"

	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return readExisting()
		}
		return zero, fmt.Errorf("store: create master key: %w", err)
	}
	_, writeErr := f.WriteString(encoded)
	_ = f.Chmod(0o600)
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(keyPath)
		return zero, fmt.Errorf("store: write master key: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(keyPath)
		return zero, fmt.Errorf("store: close master key: %w", closeErr)
	}
	return generated, nil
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

// SetEncryptionKey overrides the Store's at-rest AES-256-GCM key using deterministic SHA-256 domain separation.
func (s *Store) SetEncryptionKey(rawSecret string) {
	derived := deriveStoreKey(rawSecret)
	s.encKeyMu.Lock()
	s.encKey = derived
	s.encKeyMu.Unlock()
}

func (s *Store) encryptionKey() [32]byte {
	s.encKeyMu.RLock()
	k := s.encKey
	s.encKeyMu.RUnlock()
	return k
}

func (s *Store) encryptSecret(aad, plaintext string) (string, error) {
	return encryptSecretWithKey(s.encryptionKey(), aad, plaintext)
}

func (s *Store) decryptSecretStrict(aad, stored string) (string, error) {
	return decryptSecretStrictWithKey(s.encryptionKey(), aad, stored)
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
