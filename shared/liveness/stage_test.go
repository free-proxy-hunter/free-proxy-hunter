package liveness

import (
	"testing"
)

func TestStageString(t *testing.T) {
	for s, want := range map[Stage]string{
		StageEgress:      "egress",
		StageGeneral:     "general",
		StageUnspecified: "unspecified",
	} {
		if got := s.String(); got != want {
			t.Fatalf("Stage(%d).String() = %q, want %q", s, got, want)
		}
	}
}

func TestEchoHostOf(t *testing.T) {
	cases := map[string]string{
		"http://ident.me/json":       "ident.me",
		"http://ifconfig.me/ip":      "ifconfig.me",
		"http://ip-api.com/json/abc": "ip-api.com",
		"://bad":                     "",
	}
	for raw, want := range cases {
		if got := EchoHostOf(raw); got != want {
			t.Fatalf("EchoHostOf(%q) = %q, want %q", raw, got, want)
		}
	}
}
