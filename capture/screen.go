package capture

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/url"
	"regexp"
	"strings"
)

// A request's query string and body are kept in scoped evidence only when
// they pass this screen. The screen is deliberately broad: anything that
// looks like a credential keeps the old behaviour, where the part is dropped
// and the exchange is incomplete and can never be finding proof.

var sensitiveNamePart = []string{
	"pass", "pwd", "secret", "token", "key", "auth", "session", "sess", "sid", "cookie", "cred",
	"sign", "sig", "jwt", "bearer", "otp", "pin", "ssn", "card", "cvv", "cvc", "iban", "private", "saml", "assertion", "nonce", "csrf", "xsrf", "code",
}

var opaqueValue = regexp.MustCompile(`^[A-Za-z0-9+/=_.~-]{32,}$`)

// SensitiveParamName reports whether a parameter or field name suggests a
// credential.
func SensitiveParamName(name string) bool {
	n := strings.ToLower(name)
	for _, part := range sensitiveNamePart {
		if strings.Contains(n, part) {
			return true
		}
	}
	return false
}

// SensitiveValue reports whether a value looks like a credential: a long
// unbroken token, a JWT, or an authorization scheme.
func SensitiveValue(v string) bool {
	if len(v) > 2048 {
		return true
	}
	l := strings.ToLower(v)
	if strings.HasPrefix(v, "eyJ") || strings.HasPrefix(l, "bearer ") || strings.HasPrefix(l, "basic ") {
		return true
	}
	return opaqueValue.MatchString(v)
}

// QueryAdmitted reports whether a raw query string may be kept in evidence.
// An empty query is admitted.
func QueryAdmitted(raw string) bool {
	if raw == "" {
		return true
	}
	return len(raw) <= 4096 && formAdmitted(raw)
}

// BodyAdmitted reports whether a request body may be kept in evidence. Only
// form and JSON bodies are read; any other type is not admitted, because
// nothing can be said about what it holds. An empty body is admitted.
func BodyAdmitted(contentType string, body []byte) bool {
	if len(body) == 0 {
		return true
	}
	if len(body) > MaxBody {
		return false
	}
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch media {
	case "application/x-www-form-urlencoded":
		return formAdmitted(string(body))
	case "application/json":
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil || dec.More() {
			return false
		}
		return jsonAdmitted(v, 0)
	}
	return false
}

func formAdmitted(raw string) bool {
	if strings.Contains(raw, ";") {
		return false
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	for name, vals := range values {
		if SensitiveParamName(name) {
			return false
		}
		for _, v := range vals {
			if SensitiveValue(v) {
				return false
			}
		}
	}
	return true
}

func jsonAdmitted(v any, depth int) bool {
	if depth > 32 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for name, child := range x {
			if SensitiveParamName(name) || !jsonAdmitted(child, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range x {
			if !jsonAdmitted(child, depth+1) {
				return false
			}
		}
	case string:
		return !SensitiveValue(x)
	}
	return true
}
