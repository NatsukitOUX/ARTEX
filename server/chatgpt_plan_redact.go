package server

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	actool "github.com/Autumn-27/norma/tool"
)

// What a pilot task hands to the model is sent to the model provider. The
// records a pilot reads are synthetic today, but nothing about a captured
// response or a stored note says it holds no credential, so the text is
// screened on its way out: values that look like credentials are replaced,
// and a result is cut at a fixed size.
//
// The screen is a set of patterns, deliberately broad. It removes what looks
// like a credential; it cannot know what is one. A secret in a shape that is
// not listed here passes. It is a reduction of exposure, not a guarantee,
// and it is not a reason to point a pilot at a target that returns secrets.

const (
	planRedacted = "[redacted by ARTEX]"
	// planPilotReadLimit is the most characters of one read result that
	// reach the model.
	planPilotReadLimit = 6000
)

var (
	// Header lines whose value is a credential by the header's meaning.
	planRedactHeader = regexp.MustCompile(`(?im)^([ \t]*(?:set-cookie2?|cookie|authorization|proxy-authorization|www-authenticate|proxy-authenticate|authentication-info|x-amz-security-token|[a-z0-9-]*(?:api-?key|token|secret|session|csrf|xsrf|passw|credential|signature)[a-z0-9-]*)[ \t]*:)[^\r\n]*`)
	// A PEM block of key material.
	planRedactPEM = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*(?:PRIVATE KEY|CERTIFICATE REQUEST|OPENSSH PRIVATE KEY)-----[\s\S]*?(?:-----END [A-Z0-9 ]*-----|\z)`)
	// name=value and "name":"value" where the name says credential. The
	// value keeps its quotes, so JSON stays JSON.
	planRedactNamed = regexp.MustCompile(`(?i)((?:\\?["'])?[a-z0-9_.\-]*(?:passw|pwd|secret|token|api[_\-]?key|apikey|access[_\-]?key|private[_\-]?key|session|credential|auth|cookie|csrf|xsrf|jwt|bearer|signature)[a-z0-9_.\-]*(?:\\?["'])?[ \t]*[:=][ \t]*)(\\?"(?:[^"\\\r\n]|\\[^"])*\\?"|'[^'\r\n]*'|[^\s&,;"'{}\[\]<>]+)`)
	// An authorization scheme followed by its credential.
	planRedactScheme = regexp.MustCompile(`(?i)\b(bearer|basic|negotiate|digest|ntlm)[ \t]+[a-z0-9+/=_.~\-]{8,}`)
	// A JSON Web Token.
	planRedactJWT = regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{4,}\.[A-Za-z0-9_\-]{4,}(?:\.[A-Za-z0-9_\-]*)?`)
	// Well-known key prefixes.
	planRedactPrefixed = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_\-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9\-]{10,}|AKIA[0-9A-Z]{16}|ASIA[0-9A-Z]{16}|AIza[0-9A-Za-z_\-]{30,}|glpat-[A-Za-z0-9_\-]{16,})`)
	// A long unbroken run: a hex digest, a base64 or base64url token, an API
	// key. Thirty-two characters and no separator but these.
	planRedactOpaque = regexp.MustCompile(`[A-Za-z0-9+_=\-]{32,}`)
)

// planRedactSecrets replaces what looks like a credential in text and
// reports how many replacements it made.
func planRedactSecrets(text string) (string, int) {
	if text == "" {
		return text, 0
	}
	n := 0
	count := func(s string) string { n++; return s }
	text = planRedactPEM.ReplaceAllStringFunc(text, func(string) string { return count(planRedacted) })
	text = planRedactHeader.ReplaceAllStringFunc(text, func(m string) string {
		out := planRedactHeader.ReplaceAllString(m, "${1} "+planRedacted)
		if out == m {
			return m
		}
		return count(out)
	})
	// Before the named values: "Authorization: Bearer x" inside running text
	// is a name, a scheme and a credential, and the credential is the third.
	text = planRedactScheme.ReplaceAllStringFunc(text, func(m string) string {
		return count(planRedactScheme.ReplaceAllString(m, "${1} "+planRedacted))
	})
	text = planRedactNamed.ReplaceAllStringFunc(text, func(m string) string {
		parts := planRedactNamed.FindStringSubmatch(m)
		value := parts[2]
		if strings.Contains(value, planRedacted) {
			return m
		}
		switch {
		case strings.HasPrefix(value, `\"`):
			value = `\"` + planRedacted + `\"`
		case strings.HasPrefix(value, `"`):
			value = `"` + planRedacted + `"`
		case strings.HasPrefix(value, `'`):
			value = `'` + planRedacted + `'`
		default:
			value = planRedacted
		}
		return count(parts[1] + value)
	})
	for _, re := range []*regexp.Regexp{planRedactJWT, planRedactPrefixed, planRedactOpaque} {
		text = re.ReplaceAllStringFunc(text, func(string) string { return count(planRedacted) })
	}
	return text, n
}

// planClip cuts text at limit characters and says so.
func planClip(text string, limit int) (string, bool) {
	if limit <= 0 || len(text) <= limit {
		return text, false
	}
	cut := limit
	for cut > 0 && cut < len(text) && text[cut]&0xC0 == 0x80 {
		cut-- // not inside a UTF-8 sequence
	}
	return text[:cut] + fmt.Sprintf("\n[cut by ARTEX: %d of %d characters shown]", cut, len(text)), true
}

// planPilotScreened wraps a tool of a pilot task so that its result is
// screened for credentials and, with a limit, cut. Errors are screened too.
// The tool itself, its name and its schema are unchanged.
func planPilotScreened(inner actool.CoreTool, limit int) actool.CoreTool {
	return actool.Build(actool.Spec{Name: inner.Name(), Description: inner.Description(), Schema: inner.InputSchema(),
		ReadOnly: func(json.RawMessage) bool { return true },
		Run: func(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			res, err := inner.Call(ctx, in, tc)
			if err != nil {
				return res, err
			}
			text, _ := planRedactSecrets(res.Flatten())
			text, _ = planClip(text, limit)
			if res.IsError {
				return actool.Errorf(text), nil
			}
			return actool.Text(text), nil
		}})
}
