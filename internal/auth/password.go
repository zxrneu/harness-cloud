package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	argon2Time    uint32 = 3
	argon2Memory  uint32 = 64 * 1024 // 64 MiB
	argon2Threads uint8  = 2
	argon2KeyLen  uint32 = 32
	argon2SaltLen        = 16

	minPasswordRunes = 8
	maxPasswordRunes = 128
)

var (
	usernamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,31}$`)
	reservedUsernames = map[string]bool{
		"admin":         true,
		"administrator": true,
		"root":          true,
		"system":        true,
		"auth":          true,
		"login":         true,
		"logout":        true,
		"register":      true,
		"account":       true,
		"portal":        true,
		"api":           true,
		"cloud-api":     true,
		"healthz":       true,
		"metrics":       true,
		"static":        true,
		"assets":        true,
		"u":             true,
		"me":            true,
		"default":       true,
	}

	dummyHashOnce sync.Once
	dummyHashVal  string
)

// NormalizeUsername trims surrounding whitespace and lowercases a username.
func NormalizeUsername(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// ValidateUsername checks that a new username is a safe, non-reserved tenant identifier (2-32 chars).
func ValidateUsername(username string) error {
	if !usernamePattern.MatchString(username) {
		return errors.New("用户名需为 2-32 位小写字母、数字、下划线或连字符，且以字母或数字开头")
	}
	if reservedUsernames[username] {
		return fmt.Errorf("用户名 %q 为系统保留名称，请更换其他用户名", username)
	}
	return nil
}

// ValidatePassword enforces the baseline 8-128 character password length policy.
func ValidatePassword(password string) error {
	n := utf8.RuneCountInString(password)
	if n < minPasswordRunes {
		return fmt.Errorf("密码长度至少需要 %d 个字符", minPasswordRunes)
	}
	if n > maxPasswordRunes {
		return fmt.Errorf("密码长度不能超过 %d 个字符", maxPasswordRunes)
	}
	return nil
}

// ValidateEmail checks an optional email address for basic sanity without requiring SMTP delivery.
func ValidateEmail(email string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	if len(email) > 120 || strings.ContainsAny(email, " \t\r\n") {
		return errors.New("邮箱格式无效")
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 || strings.Contains(email[at+1:], "@") {
		return errors.New("邮箱格式无效")
	}
	return nil
}

// ValidateDisplayName checks an optional display name.
func ValidateDisplayName(name string) error {
	if utf8.RuneCountInString(strings.TrimSpace(name)) > 64 {
		return errors.New("昵称长度不能超过 64 个字符")
	}
	return nil
}

// HashPassword derives a PHC-formatted Argon2id password hash with a fresh 16-byte random salt.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argon2Memory,
		argon2Time,
		argon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword verifies a plaintext password against a PHC-formatted Argon2id hash in constant time.
func VerifyPassword(password, encodedHash string) bool {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	var memory, iterations uint32
	var threads uint8
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return false
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return false
		}
		switch k {
		case "m":
			memory = uint32(n)
		case "t":
			iterations = uint32(n)
		case "p":
			if n == 0 || n > 255 {
				return false
			}
			threads = uint8(n)
		default:
			return false
		}
	}
	if memory == 0 || iterations == 0 || threads == 0 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, iterations, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

// VerifyDummyPassword performs a constant-cost Argon2id check for nonexistent accounts to mitigate timing enumeration.
func VerifyDummyPassword(password string) {
	dummyHashOnce.Do(func() {
		h, err := HashPassword("dsh-cloud-dummy-verification-secret")
		if err == nil {
			dummyHashVal = h
		}
	})
	if dummyHashVal != "" {
		_ = VerifyPassword(password, dummyHashVal)
	}
}

// GenerateRandomToken returns a URL-safe random token with numBytes of cryptographic entropy.
func GenerateRandomToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashSessionToken returns the lowercase hex SHA-256 digest stored in user_sessions.token_hash.
func HashSessionToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// SanitizeNextURL validates a post-login redirect target, allowing only safe same-origin relative paths
// outside /auth/* to prevent Open Redirects and login redirect loops.
func SanitizeNextURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, `/\`) {
		return ""
	}
	if strings.ContainsAny(raw, "\r\n\x00\\") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return ""
	}
	if u.Path == "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return ""
	}
	if u.Path == "/auth" || strings.HasPrefix(u.Path, "/auth/") {
		return ""
	}
	return u.RequestURI()
}
