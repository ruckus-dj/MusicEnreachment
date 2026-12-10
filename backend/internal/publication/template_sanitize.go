package publication

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode"
)

func sanitizePublicationComponent(value string) string {
	text := strings.ToValidUTF8(value, "")
	if strings.IndexFunc(text, unsafePublicationNameRune) >= 0 {
		pieces := strings.FieldsFunc(text, unsafePublicationNameRune)
		parts := pieces[:0]
		for _, piece := range pieces {
			if part := strings.TrimSpace(piece); part != "" {
				parts = append(parts, part)
			}
		}
		text = strings.Join(parts, " - ")
	}
	text = strings.TrimRightFunc(text, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	if text == "" {
		digest := sha256.Sum256([]byte(value))
		return fmt.Sprintf("Untitled-%x", digest[:4])
	}
	base, _, _ := strings.Cut(text, ".")
	switch strings.ToUpper(strings.TrimSpace(base)) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³":
		return "_" + text
	}
	return text
}

func unsafePublicationNameRune(r rune) bool {
	return unicode.IsControl(r) || strings.ContainsRune(`/\<>:"|?*`, r)
}
