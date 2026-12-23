package subscription

import (
	"encoding/binary"
	"strings"
)

// ParseConnectionIdentity separates parser rejection from unsupported identity.
// Identity bytes may contain credentials and must not be logged.
func ParseConnectionIdentity(dst []byte, raw string) (Node, []byte, bool, bool) {
	n, ok := parseNode(raw)
	if !ok {
		return Node{}, dst, false, false
	}
	identity, identified := appendConnectionIdentity(dst, n, true)
	return n, identity, true, identified
}

// AppendConnectionIdentity emits credential-bearing bytes; callers must not log them.
func AppendConnectionIdentity(dst []byte, n Node) ([]byte, bool) {
	return appendConnectionIdentity(dst, n, false)
}

func appendConnectionIdentity(dst []byte, n Node, validated bool) ([]byte, bool) {
	sep := strings.Index(n.Raw, schemeSep)
	if sep <= 0 || !strings.EqualFold(n.Raw[:sep], string(n.Scheme)) {
		return dst, false
	}
	payload := n.Raw[sep+len(schemeSep):]
	switch n.Scheme {
	case SchemeVmess:
		if strings.IndexByte(vmessBody(payload), '@') >= 0 {
			if !validated {
				if _, _, ok := splitVmessAEAD(payload); !ok {
					return dst, false
				}
			}
			dst = appendIdentityDomain(dst, "vmess/aead")
			return appendIdentityString(dst, vmessBody(payload)), true
		}
		return appendVmessIdentity(dst, payload)
	case SchemeSSR:
		return appendSSRIdentity(dst, payload)
	case "vless", "trojan", "hysteria", schemeHysteria2, schemeHy2, "tuic", "anytls", "http", "https", "socks5", SchemeSS, SchemeMieru:
		if !validated {
			var ok bool
			n, ok = parseNode(n.Raw)
			if !ok {
				return dst, false
			}
		}
		end := len(n.Raw)
		if n.FragmentIdx >= 0 {
			end = n.FragmentIdx
		}
		dst = appendIdentityDomain(dst, string(n.Scheme))
		return appendIdentityString(dst, n.Raw[sep+len(schemeSep):end]), true
	default:
		return dst, false
	}
}

func appendVmessIdentity(dst []byte, payload string) ([]byte, bool) {
	doc, ok := decodeVmessPayload(payload)
	if !ok {
		return dst, false
	}
	fields, ok := vmessFields(doc)
	if !ok || jsonValueString(fields.add) == "" || jsonValueString(fields.port) == "" {
		return dst, false
	}
	dst = appendIdentityDomain(dst, "vmess/json")
	for i := skipJSONSpace(doc, 0) + 1; ; {
		i = skipJSONSpace(doc, i)
		if doc[i] == '}' {
			return dst, true
		}
		keyEnd := endOfJSONString(doc, i)
		key := doc[i:keyEnd]
		i = skipJSONSpace(doc, skipJSONSpace(doc, keyEnd)+1)
		valueEnd := endOfJSONValue(doc, i)
		if !jsonKeyEquals(key, "ps") {
			dst = appendIdentityBytes(dst, key)
			dst = appendIdentityBytes(dst, doc[i:valueEnd])
		}
		i = skipJSONSpace(doc, valueEnd)
		if doc[i] == ',' {
			i++
		}
	}
}

func appendSSRIdentity(dst []byte, payload string) ([]byte, bool) {
	var scratch [ssrQueryHint]queryPair
	head, query, ok := decodeSSR(payload, scratch[:0])
	if !ok {
		return dst, false
	}
	server, rest, _ := strings.Cut(head, ":")
	port, _, _ := strings.Cut(rest, ":")
	if _, valid := portNumber(port); server == "" || !valid {
		return dst, false
	}
	dst = appendIdentityDomain(dst, "ssr")
	dst = appendIdentityString(dst, head)
	for _, pair := range query {
		if pair.key == "remarks" || pair.key == "group" {
			continue
		}
		dst = appendIdentityString(dst, pair.key)
		dst = appendIdentityString(dst, pair.value)
	}
	return dst, true
}

func appendIdentityDomain(dst []byte, scheme string) []byte {
	dst = appendIdentityString(dst, "source-outcome/connection/v1")
	return appendIdentityString(dst, scheme)
}

func appendIdentityLength(dst []byte, length int) []byte {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(length))
	return append(dst, size[:]...)
}

func appendIdentityString(dst []byte, value string) []byte {
	return append(appendIdentityLength(dst, len(value)), value...)
}

func appendIdentityBytes(dst, value []byte) []byte {
	return append(appendIdentityLength(dst, len(value)), value...)
}
