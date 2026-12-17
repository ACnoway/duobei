package engine

import (
	"regexp"
	"strings"
)

var (
	urlCredRegex = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^:@/\s]+):([^@/\s]+)@`)
	envSecRegex  = regexp.MustCompile(`(?i)(RESTIC_PASSWORD|PASSWORD|SECRET|TOKEN|ACCESS_KEY|AUTHORIZATION)=([^\s"']+)`)
)

// Redact removes known secret values and URL/env credential patterns from log lines and error messages.
func Redact(text string, secrets []string) string {
	out := text
	for _, sec := range secrets {
		if len(sec) >= 3 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	out = urlCredRegex.ReplaceAllString(out, `${1}${2}:[REDACTED]@`)
	out = envSecRegex.ReplaceAllString(out, `${1}=[REDACTED]`)
	return out
}
