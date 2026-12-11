package capture

import (
	"strings"
	"testing"
)

func TestQueryAdmitted(t *testing.T) {
	for _, q := range []string{"", "id=7", "page=2&sort=name", "q=hello+world&lang=en", "a=1&a=2", "path=%2Fetc%2Fhosts", "id=1%27+OR+1%3D1--"} {
		if !QueryAdmitted(q) {
			t.Errorf("%q refused", q)
		}
	}
	for _, q := range []string{"token=abc", "access_token=x", "api_key=1", "apikey=1", "password=p", "PASSWD=p", "secret=1", "oauth=private", "session=1", "sid=1", "sig=ab", "X-Amz-Signature=ab",
		"code=123", "csrf=1", "id=eyJhbGciOiJIUzI1NiJ9.e30.x", "h=Bearer+abc", "v=" + strings.Repeat("a", 32), "v=" + strings.Repeat("ab", 2000), "a=1;b=2", "a=%zz",
		"u=Basic+dXNlcjpwYXNz"} {
		if QueryAdmitted(q) {
			t.Errorf("%q admitted", q)
		}
	}
}

func TestBodyAdmitted(t *testing.T) {
	ok := []struct{ ct, body string }{
		{"", ""},
		{"application/x-www-form-urlencoded", "name=alice&comment=hello"},
		{"application/json", `{"name":"alice","tags":["a","b"],"n":3,"nested":{"x":null,"y":true}}`},
		{"application/json; charset=utf-8", `[1,2,3]`},
	}
	for _, c := range ok {
		if !BodyAdmitted(c.ct, []byte(c.body)) {
			t.Errorf("%s %q refused", c.ct, c.body)
		}
	}
	bad := []struct{ ct, body string }{
		{"", "x"},
		{"text/plain", "hello"},
		{"multipart/form-data; boundary=x", "--x--"},
		{"application/xml", "<a/>"},
		{"application/octet-stream", "\x00"},
		{"application/x-www-form-urlencoded", "user=a&password=b"},
		{"application/json", `{"user":"a","password":"b"}`},
		{"application/json", `{"a":{"b":[{"api_key":"k"}]}}`},
		{"application/json", `{"a":"eyJhbGciOiJIUzI1NiJ9.e30.x"}`},
		{"application/json", `{"a":1} {"b":2}`},
		{"application/json", `{"a":`},
		{"application/json", strings.Repeat("[", 40) + strings.Repeat("]", 40)},
		{"application/json", `"` + strings.Repeat("a", MaxBody) + `"`},
		{"not a type;;", "a=1"},
	}
	for _, c := range bad {
		if BodyAdmitted(c.ct, []byte(c.body)) {
			t.Errorf("%s %.40q admitted", c.ct, c.body)
		}
	}
}
