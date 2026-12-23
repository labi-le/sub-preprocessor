package subscription

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func identityNode(t *testing.T, raw string) Node {
	t.Helper()
	n, ok := parseNode(raw)
	if !ok {
		t.Fatal("identity fixture did not parse")
	}
	return n
}

func connectionIdentity(t *testing.T, raw string) []byte {
	t.Helper()
	id, ok := AppendConnectionIdentity(nil, identityNode(t, raw))
	if !ok {
		t.Fatal("supported fixture has no identity")
	}
	return id
}

func identityEncoded(scheme, payload string) string {
	return scheme + "://" + base64.RawStdEncoding.EncodeToString([]byte(payload))
}

func assertIdentityPair(t *testing.T, a, b string, equal bool) {
	t.Helper()
	if bytes.Equal(connectionIdentity(t, a), connectionIdentity(t, b)) != equal {
		t.Fatalf("identity equality: want %v", equal)
	}
}

func TestConnectionIdentityDisplayOnly(t *testing.T) {
	for _, scheme := range []string{"vless", "trojan", "hysteria", "hysteria2", "hy2", "tuic", "anytls", "http", "https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			raw := scheme + "://user:password@example.com:443/path?security=tls&sni=example.com&future=x&future=y"
			assertIdentityPair(t, raw+"#original", raw+"#[GEO:DE] source name#suffix", true)
			assertIdentityPair(t, raw, raw+"#name", true)
		})
	}
	for name, raw := range map[string]string{
		"ss-sip002":  "ss://YWVzLTEyOC1nY206cGFzcw@example.com:443/?plugin=obfs-local%3Bobfs%3Dhttp",
		"ss-legacy":  identityEncoded("ss", "aes-128-gcm:pass@example.com:443"),
		"vmess-aead": "vmess://user@example.com:443/path?type=ws&security=tls",
		"mierus":     "mierus://user:pass@example.com?port=443&protocol=TCP&port=8443&protocol=UDP",
	} {
		t.Run(name, func(t *testing.T) {
			assertIdentityPair(t, raw+"#old", raw+"#new", true)
		})
	}
	assertIdentityPair(t,
		identityEncoded("vmess", `{"add":"example.com","port":443,"id":"user","ps":"old"}`),
		identityEncoded("vmess", `{"ps":"new","add":"example.com","port":443,"id":"user"}`)+"#provenance", true)
	assertIdentityPair(t,
		identityEncoded("ssr", "example.com:443:origin:aes-128-cfb:plain:cGFzcw/?remarks=b2xk&group=YQ&obfsparam=eA"),
		identityEncoded("ssr", "example.com:443:origin:aes-128-cfb:plain:cGFzcw/?group=Yg&obfsparam=eA&remarks=bmV3")+"#provenance", true)
	body := Normalize([]byte(`{"outbounds":[{"protocol":"vless","settings":{"vnext":[{"address":"example.com","port":443,"users":[{"id":"user"}]}]},"streamSettings":{"network":"tcp"},"tag":"display"}]}`))
	var emitted []Node
	Parse(body, func(n Node) bool { emitted = append(emitted, n); return true })
	if len(emitted) != 1 {
		t.Fatal("Xray fixture must emit one node")
	}
	assertIdentityPair(t, emitted[0].Raw, strings.Split(emitted[0].Raw, "#")[0]+"#renamed", true)
	encodedBody := Normalize([]byte(base64.StdEncoding.EncodeToString(body)))
	decodedCount := 0
	Parse(encodedBody, func(n Node) bool {
		decodedCount++
		assertIdentityPair(t, emitted[0].Raw, n.Raw, true)
		return true
	})
	if decodedCount != 1 {
		t.Fatal("encoded fixture must retain the emitted connection")
	}
}

func TestConnectionIdentityCredentialsTransportAndUnknownFields(t *testing.T) {
	for _, scheme := range []string{"vless", "trojan", "hysteria", "hysteria2", "hy2", "tuic", "anytls", "http", "https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			base := scheme + "://user:pass@example.com:443/path?security=tls&sni=one&future=x"
			for _, change := range [][2]string{{"user:pass", "user:other"}, {"security=tls", "security=none"}, {"sni=one", "sni=two"}, {"/path", "/other"}, {"future=x", "future=y"}} {
				assertIdentityPair(t, base, strings.Replace(base, change[0], change[1], 1), false)
			}
		})
	}
	base := "vless://user@example.com:443/path?security=tls&sni=one&future=x&future=y"
	for _, changed := range []string{
		strings.Replace(base, "user@", "other@", 1),
		strings.Replace(base, "security=tls", "security=none", 1),
		strings.Replace(base, "sni=one", "sni=two", 1),
		strings.Replace(base, "/path?", "/other?", 1),
		strings.Replace(base, "future=x", "future=z", 1),
		strings.Replace(base, "future=x&future=y", "future=y&future=x", 1),
		strings.Replace(base, "/path?", "/%70ath?", 1),
		strings.Replace(base, "vless://", "trojan://", 1),
	} {
		assertIdentityPair(t, base, changed, false)
	}
	for _, scheme := range []string{"ss", "vmess"} {
		schemeBase := scheme + "://user@example.com:443/path?plugin=one&unknown=x"
		for _, change := range [][2]string{{"user@", "other@"}, {"plugin=one", "plugin=two"}, {"unknown=x", "unknown=y"}, {"/path", "/other"}} {
			assertIdentityPair(t, schemeBase, strings.Replace(schemeBase, change[0], change[1], 1), false)
		}
	}
	assertIdentityPair(t, identityEncoded("ss", "aes-128-gcm:pass@example.com:443"), identityEncoded("ss", "aes-128-gcm:other@example.com:443"), false)
	assertIdentityPair(t, identityEncoded("vmess", `{"add":"example.com","port":443,"id":"user"}`), "vmess://user@example.com:443", false)
}

func TestConnectionIdentityVMessDuplicateAndNestedPS(t *testing.T) {
	base := `{"add":"example.com","port":443,"id":"first","ps":"old","id":"last","nested":{"ps":"transport"},"future":[1,2]}`
	for _, change := range [][2]string{{`"first"`, `"changed"`}, {`"last"`, `"changed"`}, {`"transport"`, `"changed"`}, {`[1,2]`, `[2,1]`}} {
		assertIdentityPair(t, identityEncoded("vmess", base), identityEncoded("vmess", strings.Replace(base, change[0], change[1], 1)), false)
	}
	assertIdentityPair(t, identityEncoded("vmess", base), identityEncoded("vmess", strings.Replace(base, `"ps":"old"`, `"ps":"new","\u0070s":{"anything":true},"ps":null`, 1)), true)
	assertIdentityPair(t, identityEncoded("vmess", `{"add":"example.com","port":443,"a":"bc"}`), identityEncoded("vmess", `{"add":"example.com","port":443,"ab":"c"}`), false)
}

func TestConnectionIdentitySSRRepeatedParameters(t *testing.T) {
	base := "example.com:443:origin:aes-128-cfb:plain:cGFzcw/?obfsparam=first&remarks=b2xk&obfsparam=last&protoparam=eA&future=a&future=b&group=YQ"
	assertIdentityPair(t, identityEncoded("ssr", base), identityEncoded("ssr", base+"&remarks=bmV3&group=Yg&%72emarks=eA&%67roup=eA"), true)
	for _, change := range [][2]string{{"cGFzcw/", "b3RoZXI/"}, {"origin:", "auth_sha1_v4:"}, {"plain:", "http_simple:"}, {"obfsparam=first", "obfsparam=changed"}, {"obfsparam=last", "obfsparam=changed"}, {"protoparam=eA", "protoparam=eQ"}, {"future=a&future=b", "future=b&future=a"}} {
		assertIdentityPair(t, identityEncoded("ssr", base), identityEncoded("ssr", strings.Replace(base, change[0], change[1], 1)), false)
	}
}

func TestConnectionIdentityMieruOrderedPorts(t *testing.T) {
	base := "mierus://user:pass@example.com?port=443&protocol=TCP&port=8443-8445&protocol=UDP&future=x"
	for _, change := range [][2]string{{"8443-8445", "8443-8446"}, {"protocol=UDP", "protocol=TCP"}, {"future=x", "future=y"}, {"port=443&protocol=TCP&port=8443-8445&protocol=UDP", "port=8443-8445&protocol=UDP&port=443&protocol=TCP"}} {
		assertIdentityPair(t, base, strings.Replace(base, change[0], change[1], 1), false)
	}
}

func TestConnectionIdentityUnsupportedScheme(t *testing.T) {
	for _, scheme := range []string{"wireguard", "socks", "socks5h", "unknown"} {
		n := identityNode(t, scheme+"://user@example.com:443#name")
		prefix := []byte("retained-prefix")
		got, ok := AppendConnectionIdentity(prefix, n)
		if ok || !bytes.Equal(got, prefix) {
			t.Fatal("unsupported scheme retained an identity")
		}
	}
	for _, raw := range []string{
		"ss://invalid", "mierus://user:pass@example.com?port=bad&protocol=TCP", "vmess://user@example.com:bad",
		identityEncoded("vmess", `{"add":"example.com","port":443} trailing`),
		identityEncoded("vmess", `{"add":"example.com","port":443,"nested":[}`),
		identityEncoded("vmess", `[]`),
		identityEncoded("vmess", `{"add":"example.com"}`),
		identityEncoded("vmess", `{"port":443}`),
		identityEncoded("ssr", "example.com:0:origin:aes:plain:pass/?"),
		identityEncoded("ssr", "example.com:443:origin:aes:plain:pass/?unknown=%zz"),
	} {
		scheme, _, _ := strings.Cut(raw, "://")
		prefix := []byte("retained-prefix")
		got, ok := AppendConnectionIdentity(prefix, Node{Raw: raw, Scheme: Scheme(scheme), FragmentIdx: -1})
		if ok || !bytes.Equal(got, prefix) {
			t.Fatal("invalid input retained a partial identity")
		}
	}
}

func TestConnectionIdentityCombinedParse(t *testing.T) {
	for _, raw := range []string{
		"VLESS://user@example.com:443/path?future=x#name",
		"ss://user@example.com:443?plugin=one#name",
		identityEncoded("ss", "aes-128-gcm:pass@example.com:443") + "#name",
		"mierus://user:pass@example.com?port=443&protocol=TCP&port=8443&protocol=UDP#name",
		"vmess://user@example.com:443/path?type=ws#name",
		identityEncoded("vmess", `{"add":"example.com","port":443,"ps":"name","id":"user"}`),
		identityEncoded("ssr", "example.com:443:origin:aes-128-cfb:plain:cGFzcw/?remarks=b2xk&future=x"),
	} {
		wantNode := identityNode(t, raw)
		wantID := connectionIdentity(t, raw)
		buf := make([]byte, 3, 2048)
		copy(buf, "pre")
		n, got, parsed, identified := ParseConnectionIdentity(buf, raw)
		if !parsed || !identified || n != wantNode || &got[0] != &buf[0] || string(got[:3]) != "pre" || !bytes.Equal(got[3:], wantID) {
			t.Fatal("combined parse did not preserve parser and append contracts")
		}
	}
	for _, tc := range []struct {
		raw    string
		parsed bool
	}{
		{"unknown://user@example.com:443#name", true},
		{"socks5h://user@example.com:443#name", true},
		{"ss://invalid", false},
		{"mierus://user@example.com?port=bad&protocol=TCP", false},
		{"vless://user@example.com", false},
	} {
		prefix := []byte("pre")
		_, got, parsed, identified := ParseConnectionIdentity(prefix, tc.raw)
		if parsed != tc.parsed || identified || !bytes.Equal(got, prefix) {
			t.Fatal("combined parse lost unsupported versus invalid distinction")
		}
	}
	for _, raw := range []string{"vless://user@example.com", "ss://invalid", "mierus://user@example.com?port=bad&protocol=TCP"} {
		scheme, _, _ := strings.Cut(raw, "://")
		_, ok := AppendConnectionIdentity(nil, Node{Raw: raw, Scheme: Scheme(scheme), Server: "example.com", Port: "443", FragmentIdx: -1})
		if ok {
			t.Fatal("manually constructed node bypassed standalone validation")
		}
	}
}

func TestConnectionIdentityReusesDestination(t *testing.T) {
	n := identityNode(t, "vless://user@example.com:443/path?future=x#name")
	want := connectionIdentity(t, n.Raw)
	buf := make([]byte, 3, 1024)
	copy(buf, "pre")
	start := &buf[0]
	got, ok := AppendConnectionIdentity(buf, n)
	if !ok || &got[0] != start || string(got[:3]) != "pre" || !bytes.Equal(got[3:], want) {
		t.Fatal("append failed to preserve and reuse the supplied destination")
	}
	n.Name = "different provenance"
	n.Server = "192.0.2.1"
	got, ok = AppendConnectionIdentity(got[:3], n)
	if !ok || !bytes.Equal(got[3:], want) {
		t.Fatal("derived node fields changed the raw connection identity")
	}
}
