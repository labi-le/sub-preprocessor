package stable_test

import (
	"encoding/base64"
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"domains.lst/sub-preprocessor/internal/preprocess"
	"domains.lst/sub-preprocessor/internal/stable"
)

func membershipBody(index int, name string, nodes ...preprocess.NodeResult) stable.SourceBody {
	return stable.SourceBody{
		SourceIndex: index, Name: name, Nodes: nodes,
		Evidence: preprocess.SourceEvidence{Decoded: true, Complete: true},
	}
}

func membershipNode(raw string, verified bool) preprocess.NodeResult {
	return preprocess.NodeResult{Raw: raw, IP: netip.MustParseAddr("192.0.2.9"), Verified: verified}
}

func TestMergeMembershipMirrorsReverseOrder(t *testing.T) {
	t.Parallel()
	for _, names := range [][2]string{{"alpha", "beta"}, {"beta", "alpha"}} {
		got := stable.Merge([]stable.SourceBody{
			membershipBody(0, names[0], membershipNode("vless://u@host.example:443?security=tls#one", true)),
			membershipBody(1, names[1], membershipNode("vless://u@host.example:443?security=tls#two", true)),
		})
		if len(got.Entries) != 1 || got.Entries[0].Label != names[0]+"-001" || !got.Entries[0].Verified {
			t.Fatalf("selection = %+v", got.Entries)
		}
		want := []stable.MembershipEdge{{EntryIndex: 0, SourceIndex: 0, Verified: true}, {EntryIndex: 0, SourceIndex: 1, Verified: true}}
		if !slices.Equal(got.Membership.Edges, want) || !got.Sources[0].Complete || !got.Sources[1].Complete {
			t.Fatalf("membership = %+v; sources = %+v", got.Membership, got.Sources)
		}
	}
}

func TestMergeMembershipRepeatedNode(t *testing.T) {
	t.Parallel()
	first := membershipNode("vless://u@host.example:443#one", false)
	second := membershipNode("vless://u@other.example:443#two", true)
	verified := first
	verified.Verified = true
	got := stable.Merge([]stable.SourceBody{
		membershipBody(0, "alpha", first, second, verified, first),
		membershipBody(1, "beta", first, first),
	})
	want := []stable.MembershipEdge{
		{EntryIndex: 0, SourceIndex: 0, Verified: true},
		{EntryIndex: 1, SourceIndex: 0, Verified: true},
		{EntryIndex: 0, SourceIndex: 1, Verified: false},
	}
	if len(got.Entries) != 2 || !slices.Equal(got.Membership.Edges, want) {
		t.Fatalf("merge = %+v", got)
	}
	if got.Entries[0].Verified {
		t.Fatal("membership OR changed the selected occurrence's verification")
	}
}

func TestMergeMembershipDifferentResolvedIP(t *testing.T) {
	t.Parallel()
	a := membershipNode("vless://u@host.example:443#one", true)
	b := a
	b.IP = netip.MustParseAddr("192.0.2.10")
	got := stable.Merge([]stable.SourceBody{membershipBody(0, "alpha", a), membershipBody(1, "beta", b)})
	if len(got.Entries) != 1 || got.Entries[0].IP != a.IP || len(got.Membership.Edges) != 1 || got.Membership.Edges[0].SourceIndex != 0 {
		t.Fatalf("IP mismatch shared a verdict: %+v", got)
	}
	if got.Sources[1].Complete || got.Sources[1].Unknown != 1 || !got.Sources[0].Complete {
		t.Fatalf("source evidence = %+v", got.Sources)
	}
}

func TestMergeMembershipEndpointCompetitor(t *testing.T) {
	t.Parallel()
	for _, competitor := range []string{
		"vless://other@host.example:443?security=tls",
		"vless://u@host.example:443?security=none",
		"vless://u@host.example:443?security=tls&unknown=1",
	} {
		got := stable.Merge([]stable.SourceBody{
			membershipBody(0, "alpha", membershipNode("vless://u@host.example:443?security=tls", true)),
			membershipBody(1, "beta", membershipNode(competitor, true)),
		})
		if len(got.Entries) != 1 || got.Entries[0].Label != "alpha-001" || len(got.Membership.Edges) != 1 || got.Membership.Edges[0].SourceIndex != 0 {
			t.Fatalf("competitor shared a verdict: %+v", got)
		}
		if got.Sources[1].Complete || got.Sources[1].Unknown != 1 {
			t.Fatalf("competitor evidence = %+v", got.Sources[1])
		}
	}
}

func TestMergeMembershipUnsupportedAndRelabelLoss(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, raw string
		entries   int
	}{
		{"unsupported", "wireguard://secret@host.example:443", 1},
		{"parser", "not a node", 0},
		{"placeholder", "vless://00000000-0000-0000-0000-000000000000@host.example:443", 0},
		{"malformed payload", "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"add":"host.example","port":"443",`)), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := stable.Merge([]stable.SourceBody{membershipBody(0, "alpha", membershipNode(tc.raw, true))})
			if len(got.Entries) != tc.entries || len(got.Membership.Edges) != 0 || got.Sources[0].Complete || got.Sources[0].Unknown != 1 {
				t.Fatalf("lost candidate evidence: %+v", got)
			}
		})
	}
}

func TestMergeMembershipIdentityArenaGrowth(t *testing.T) {
	t.Parallel()
	const count = 128
	nodes := make([]preprocess.NodeResult, count)
	for i := range nodes {
		nodes[i] = membershipNode(fmt.Sprintf("vless://u@node%d.example:443?security=tls&path=/connection/%d", i, i), true)
	}
	reversed := slices.Clone(nodes)
	slices.Reverse(reversed)
	got := stable.Merge([]stable.SourceBody{
		membershipBody(0, "alpha", nodes...),
		membershipBody(1, "beta", reversed...),
	})
	if len(got.Entries) != count || len(got.Membership.Edges) != 2*count {
		t.Fatalf("entries = %d, edges = %d", len(got.Entries), len(got.Membership.Edges))
	}
	for i := range count {
		if edge := got.Membership.Edges[count+i]; edge.EntryIndex != count-1-i || edge.SourceIndex != 1 || !edge.Verified {
			t.Fatalf("mirror edge %d = %+v", i, edge)
		}
	}
}

func TestMergeMembershipPreservesEmptyAndFailedSources(t *testing.T) {
	t.Parallel()
	empty := preprocess.SourceEvidence{Decoded: true, Complete: true, Empty: true}
	got := stable.Merge([]stable.SourceBody{
		{SourceIndex: 0, Name: "failed", Evidence: preprocess.SourceEvidence{Unknown: 1}},
		{SourceIndex: 1, Name: "empty", Evidence: empty},
		membershipBody(2, "alpha", membershipNode("vless://u@host.example:443", true)),
	})
	if len(got.Sources) != 3 || got.Sources[0].Unknown != 1 || got.Sources[1] != empty || len(got.Membership.Edges) != 1 || got.Membership.Edges[0].SourceIndex != 2 {
		t.Fatalf("source positions lost: %+v", got)
	}
}
