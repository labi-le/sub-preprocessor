package stable_test

import (
	"fmt"
	"testing"

	"domains.lst/sub-preprocessor/internal/preprocess"
	"domains.lst/sub-preprocessor/internal/stable"
)

var membershipBenchmarkSink stable.MergeResult

func benchmarkMembershipBodies(sources, nodes int, mirrored bool) []stable.SourceBody {
	bodies := make([]stable.SourceBody, sources)
	for source := range bodies {
		prefix := source
		if mirrored {
			prefix = 0
		}
		results := make([]preprocess.NodeResult, nodes)
		for node := range results {
			results[node] = membershipNode(fmt.Sprintf("vless://u@s%d-n%d.example:443?security=tls#node", prefix, node), true)
		}
		bodies[source] = membershipBody(source, fmt.Sprintf("source%d", source), results...)
	}
	return bodies
}

func BenchmarkMergeMembershipMirrored(b *testing.B) {
	bodies := benchmarkMembershipBodies(32, 64, true)
	b.ReportAllocs()
	for b.Loop() {
		membershipBenchmarkSink = stable.Merge(bodies)
	}
}

func BenchmarkMergeMembershipDisjoint(b *testing.B) {
	bodies := benchmarkMembershipBodies(8, 64, false)
	b.ReportAllocs()
	for b.Loop() {
		membershipBenchmarkSink = stable.Merge(bodies)
	}
}
