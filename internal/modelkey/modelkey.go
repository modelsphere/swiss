// Package labelkey derives deterministic Kubernetes Node label keys from
// relative model paths. Both model-store and swiss share this exact encoding
// so node labels written by the agent match nodeAffinity rules generated at
// deploy time.
package modelkey

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"strings"
)

const (
	// DefaultPrefix is the default Kubernetes label prefix used by model-store.
	DefaultPrefix = "model.modelsphere.dev"
	// MaxNameLength is the Kubernetes limit for the name portion of a label key.
	MaxNameLength = 63
	hashHexLen    = 8
)

// CleanRelPath normalizes a model directory relative path using forward slashes
// with no leading or trailing slash.
func CleanRelPath(relPath string) string {
	s := filepath.ToSlash(strings.TrimSpace(relPath))
	s = strings.TrimLeft(s, "/")
	s = path.Clean(s)
	if s == "." || s == "/" {
		return ""
	}
	return strings.Trim(s, "/")
}

// IsValidLabelName reports whether s satisfies Kubernetes label name validation:
// 1..63 chars, alphanumeric start/end, body in [A-Za-z0-9-_.].
func IsValidLabelName(s string) bool {
	if len(s) == 0 || len(s) > MaxNameLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		allowed := alnum || c == '-' || c == '_' || c == '.'
		if !allowed {
			return false
		}
		if (i == 0 || i == len(s)-1) && !alnum {
			return false
		}
	}
	return true
}

// Encode converts a relative model path (e.g. "qwen32", "Qwen/Qwen2.5-72B-Instruct")
// into a valid, deterministic Kubernetes label name (<= 63 chars).
//
// Fast path: if the cleaned path contains no "/" and is already a valid K8s
// label name (<= 63 chars), it is returned verbatim for maximum readability.
//
// Fallback path: non-label characters (including "/") are replaced with "-",
// truncated so that "<prefix>-<8-char-sha256>" fits within 63 characters.
func Encode(relPath string) string {
	cleaned := CleanRelPath(relPath)
	if cleaned == "" {
		return ""
	}
	if !strings.Contains(cleaned, "/") && IsValidLabelName(cleaned) {
		return cleaned
	}

	sum := sha256.Sum256([]byte(cleaned))
	suffix := hex.EncodeToString(sum[:])[:hashHexLen]

	var b strings.Builder
	b.Grow(len(cleaned))
	prevDash := false
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if alnum || c == '_' || c == '.' {
			b.WriteByte(c)
			prevDash = false
		} else if c == '-' || c == '/' || c == ' ' {
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		} else {
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	sanitized := trimNonAlnum(b.String())
	maxPrefix := MaxNameLength - 1 - hashHexLen // 54
	if len(sanitized) > maxPrefix {
		sanitized = trimNonAlnum(sanitized[:maxPrefix])
	}
	if sanitized == "" {
		return "m-" + suffix
	}
	return sanitized + "-" + suffix
}

// FullKey returns "<prefix>/<key>", defaulting prefix to DefaultPrefix when empty.
func FullKey(prefix, key string) string {
	p := strings.TrimRight(strings.TrimSpace(prefix), "/")
	if p == "" {
		p = DefaultPrefix
	}
	return p + "/" + key
}

// SplitFullKey extracts the model key if fullKey belongs to prefix.
func SplitFullKey(prefix, fullKey string) (string, bool) {
	p := strings.TrimRight(strings.TrimSpace(prefix), "/")
	if p == "" {
		p = DefaultPrefix
	}
	pref := p + "/"
	if !strings.HasPrefix(fullKey, pref) {
		return "", false
	}
	key := strings.TrimPrefix(fullKey, pref)
	if key == "" || strings.Contains(key, "/") {
		return "", false
	}
	return key, true
}

// FromLocalPath extracts the relative path and encoded label key from a full
// hostPath (such as swiss's model.localPath) against configured modelDirs.
func FromLocalPath(localPath string, modelDirs []string) (key string, relPath string, rootDir string, ok bool) {
	cleanLocal := filepath.Clean(localPath)
	// Prefer the longest matching root directory so nested roots resolve accurately.
	bestLen := -1
	for _, dir := range modelDirs {
		cleanRoot := filepath.Clean(dir)
		if cleanRoot == "" || cleanRoot == "." {
			continue
		}
		rel, err := filepath.Rel(cleanRoot, cleanLocal)
		if err != nil || rel == "." || rel == "" || strings.HasPrefix(rel, "..") {
			continue
		}
		if len(cleanRoot) > bestLen {
			bestLen = len(cleanRoot)
			relPath = CleanRelPath(rel)
			rootDir = cleanRoot
		}
	}
	if bestLen < 0 || relPath == "" {
		return "", "", "", false
	}
	return Encode(relPath), relPath, rootDir, true
}

func trimNonAlnum(s string) string {
	isAlnum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	start := 0
	for start < len(s) && !isAlnum(s[start]) {
		start++
	}
	end := len(s)
	for end > start && !isAlnum(s[end-1]) {
		end--
	}
	return s[start:end]
}
