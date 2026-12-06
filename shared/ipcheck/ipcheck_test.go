package ipcheck

import (
	"net/http"
	"strings"
	"testing"
)

func TestIsPublicIPv4(t *testing.T) {
	public := []string{"8.8.8.8", "203.0.113.1", "1.1.1.1", "198.51.100.5"}
	for _, s := range public {
		if !IsPublicIPv4(s) {
			t.Errorf("%s 应判为公网 IPv4", s)
		}
	}
	rejected := []string{"10.0.0.1", "172.16.0.1", "192.168.1.1", "127.0.0.1", "0.0.0.0",
		"169.254.1.1", "::1", "not-an-ip", ""}
	for _, s := range rejected {
		if IsPublicIPv4(s) {
			t.Errorf("%s 不应判为公网 IPv4", s)
		}
	}
}

func TestParseIPFromResponse(t *testing.T) {
	cases := map[string]string{
		`{"origin": "203.0.113.1"}`:             "203.0.113.1",
		`{"ip": "198.51.100.5"}`:                "198.51.100.5",
		`{"query": "192.0.2.10"}`:               "192.0.2.10",
		"Your IP is 203.0.113.50 ok":            "203.0.113.50",
		"当前 IP：9.8.7.6 来自于：某地":                  "9.8.7.6",
		`{"ip": "10.0.0.1"}`:                    "", // 内网地址不回显
		`{"ip": "127.0.0.1"}`:                   "",
		`{"ip": "169.254.1.1"}`:                 "",
		"just some text without any IP address": "",
	}
	for in, want := range cases {
		if got := ParseIPFromResponse(in); got != want {
			t.Errorf("ParseIPFromResponse(%q) = %q, want %q", in, got, want)
		}
	}
}

// JSON 字段优先于裸正则：正文里先出现一个无关 IP 时不能取它。
func TestParseIPFromResponsePrefersJSONField(t *testing.T) {
	body := `{"note":"8.8.8.8 is dns","ip":"198.51.100.7"}`
	if got := ParseIPFromResponse(body); got != "198.51.100.7" {
		t.Errorf("got %q, want JSON 字段里的 198.51.100.7", got)
	}
}

func TestLooksLikeIPEcho(t *testing.T) {
	cases := []struct {
		body string
		ip   string
		want bool
	}{
		{`{"ip":"203.0.113.1"}`, "203.0.113.1", true},
		{"203.0.113.1", "203.0.113.1", true},
		{"当前 IP：203.0.113.1 来自于：某地", "203.0.113.1", true},
		{`<html><body>203.0.113.1</body></html>`, "203.0.113.1", false},
		{"<!DOCTYPE html><head></head>", "203.0.113.1", false},
		{"two ips 203.0.113.1 and 198.51.100.2", "203.0.113.1", false},
	}
	for _, c := range cases {
		if got := LooksLikeIPEcho(c.body, c.ip); got != c.want {
			t.Errorf("LooksLikeIPEcho(%q, %q) = %v, want %v", c.body, c.ip, got, c.want)
		}
	}
}

func TestIsSuccessStatus(t *testing.T) {
	for code, want := range map[int]bool{200: true, 204: true, 299: true, 301: false, 403: false, 500: false} {
		if got := IsSuccessStatus(code); got != want {
			t.Errorf("IsSuccessStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestRawHasSuccessStatus(t *testing.T) {
	cases := map[string]bool{
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n": true,
		"HTTP/1.0 204 No Content\r\n\r\n":              true,
		"HTTP/1.1 403 Forbidden\r\n\r\n":               false,
		"HTTP/1.1 302 Found\r\n\r\n":                   false,
		"\x00\x00HTTP/1.1 200 OK":                      false, // 握手尾字节混入，状态行不在行首
		"garbage":                                      false,
	}
	for in, want := range cases {
		if got := RawHasSuccessStatus(in); got != want {
			t.Errorf("RawHasSuccessStatus(%q) = %v, want %v", in, got, want)
		}
	}
}

// 响应头状态码不像 HTTP 时，Look 层不受影响，但 ReadBody 必须限长。
func TestReadBodyLimits(t *testing.T) {
	resp := &http.Response{Body: http.NoBody}
	if got := ReadBody(resp, 100); got != "" {
		t.Errorf("空 body 应返回空串, got %q", got)
	}
	long := strings.Repeat("x", 10000)
	resp = &http.Response{Body: ioNopCloser(long)}
	if got := ReadBody(resp, 1000); len(got) != 1000 {
		t.Errorf("ReadBody 应截到 1000 字节, got %d", len(got))
	}
}

type stringCloser struct{ *strings.Reader }

func (stringCloser) Close() error { return nil }

func ioNopCloser(s string) *stringCloser { return &stringCloser{strings.NewReader(s)} }
