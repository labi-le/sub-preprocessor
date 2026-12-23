package subscription

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

const evidenceOutbound = `{"protocol":"vless","settings":{"vnext":[{"address":"node.example","port":443,"users":[{"id":"u"}]}]}}`

func TestDecodeEvidenceEmptyVsInvalid(t *testing.T) {
	_, commentEvidence := NormalizeWithEvidence([]byte("# https://example.com/error"))
	if commentEvidence.State != DecodeInvalid || commentEvidence.Unknown < 1 {
		t.Fatalf("comment-only evidence = %+v", commentEvidence)
	}
	for _, tc := range []struct{ body, want string }{
		{" \t\n", ""},
		{"IAoJ", "IAoJ"},
		{" [] ", "[]"},
		{"W10=", "W10="},
		{` {"outbounds":[]} `, `{"outbounds":[]}`},
	} {
		out, ev := NormalizeWithEvidence([]byte(tc.body))
		if string(out) != tc.want || ev.State != DecodeEmpty || ev.Unknown != 0 {
			t.Fatalf("body=%q output=%q evidence=%+v", tc.body, out, ev)
		}
	}
	for _, body := range []string{"", " \r\n\t", "IAoJ", "[]", `{"outbounds":[]}`, `[{"outbounds":[]}]`, `{"outbounds":[{"protocol":"direct"},{"protocol":"freedom"},{"protocol":"block"},{"protocol":"blackhole"}]}`} {
		t.Run("empty/"+body, func(t *testing.T) {
			_, ev := NormalizeWithEvidence([]byte(body))
			if ev.State != DecodeEmpty || ev.Unknown != 0 {
				t.Fatalf("evidence = %+v, want successful empty", ev)
			}
		})
	}
	for _, body := range []string{`{}`, `[{}]`, `[null]`, `{"outbounds":null}`, "<html>error</html>", "arbitrary text", "%%%bad-base64", `{"outbounds":[`, `{"outbounds":[{"protocol":"shadowsocks"}]}`} {
		t.Run("invalid/"+body, func(t *testing.T) {
			_, ev := NormalizeWithEvidence([]byte(body))
			if (ev.State != DecodeInvalid && ev.State != DecodeIncomplete) || ev.Unknown < 1 {
				t.Fatalf("evidence = %+v, want unknown input", ev)
			}
		})
	}
}

func TestNormalizeForParsingRetainsStructuralEvidence(t *testing.T) {
	for _, tc := range []struct {
		body    string
		state   DecodeState
		unknown int
	}{
		{"vmess://corrupt", DecodeComplete, 0},
		{"vmess://corrupt\n# https://example.com/error", DecodeIncomplete, 1},
		{"# https://example.com/error", DecodeInvalid, 1},
		{`{"outbounds":[` + evidenceOutbound + `,{"protocol":"unsupported"}]}`, DecodeIncomplete, 1},
		{"[]", DecodeEmpty, 0},
	} {
		for _, encoded := range []bool{false, true} {
			input := []byte(tc.body)
			if encoded {
				input = []byte(base64.StdEncoding.EncodeToString(input))
			}
			out, ev := NormalizeForParsing(input)
			if ev.State != tc.state || ev.Unknown != tc.unknown || !bytes.Equal(out, Normalize(input)) {
				t.Fatalf("body=%q encoded=%v evidence=%+v output=%q", tc.body, encoded, ev, out)
			}
		}
	}
	_, ev := NormalizeWithEvidence([]byte("vmess://corrupt"))
	if ev.State != DecodeInvalid || ev.Unknown != 1 {
		t.Fatalf("standalone validation lost: %+v", ev)
	}
}

func checkNormalizedEvidence(t *testing.T, body string, wantNodes int, complete, encoded bool) {
	t.Helper()
	input := []byte(body)
	if encoded {
		input = []byte(base64.StdEncoding.EncodeToString(input))
	}
	out, ev := NormalizeWithEvidence(input)
	if complete {
		if ev.State != DecodeComplete || ev.Unknown != 0 {
			t.Fatalf("evidence = %+v", ev)
		}
	} else if ev.State != DecodeIncomplete || ev.Unknown < 1 {
		t.Fatalf("encoded=%v evidence = %+v, want incomplete", encoded, ev)
	}
	nodes := 0
	Parse(out, func(Node) bool { nodes++; return true })
	if nodes != wantNodes {
		t.Fatalf("nodes=%d, want %d", nodes, wantNodes)
	}
	if !bytes.Equal(out, Normalize(input)) {
		t.Fatal("legacy normalization output changed")
	}
}

func TestDecodeEvidencePartialAndTruncated(t *testing.T) {
	const uri = "vless://u@node.example:443#n"
	for _, tc := range []struct {
		name      string
		body      string
		wantNodes int
	}{
		{"valid", `{"outbounds":[` + evidenceOutbound + `]}`, 1},
		{"valid-uri", uri, 1},
		{"unsupported", `{"outbounds":[` + evidenceOutbound + `,{"protocol":"shadowsocks"}]}`, 1},
		{"failed-conversion", `{"outbounds":[` + evidenceOutbound + `,{"protocol":"vless"}]}`, 1},
		{"unsupported-only", `{"outbounds":[{"protocol":"shadowsocks"}]}`, 0},
		{"junk-line", uri + "\nnot a URI", 1},
		{"comment-line", uri + "\n# comment", 1},
		{"comment-url", uri + "\n# https://example.com/error", 1},
		{"extra-user", `{"outbounds":[` + strings.Replace(evidenceOutbound, `"users":[{"id":"u"}]`, `"users":[{"id":"u"},{"id":"other"}]`, 1) + `]}`, 1},
		{"extra-endpoint", `{"outbounds":[` + strings.Replace(evidenceOutbound, `"users":[{"id":"u"}]}]`, `"users":[{"id":"u"}]},{"address":"other.example","port":443,"users":[{"id":"other"}]}]`, 1) + `]}`, 1},
		{"invalid-uri", uri + "\nvmess://corrupt", 1},
		{"missing-outbounds", `[{"outbounds":[` + evidenceOutbound + `]},{}]`, 1},
		{"truncated", `{"outbounds":[` + strings.Repeat(evidenceOutbound+",", maxJSONOutbounds) + evidenceOutbound + `]}`, maxJSONOutbounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, encoded := range []bool{false, true} {
				checkNormalizedEvidence(t, tc.body, tc.wantNodes, tc.name == "valid" || tc.name == "valid-uri", encoded)
			}
		})
	}
}
