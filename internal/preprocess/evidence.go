package preprocess

import (
	"net/netip"

	"domains.lst/sub-preprocessor/internal/subscription"
)

type SourceEvidence struct {
	Decoded            bool
	Complete           bool
	Empty              bool
	ConclusiveRejected int
	Unknown            int
}

func sourceEvidence(decoded subscription.DecodeEvidence) SourceEvidence {
	e := SourceEvidence{Unknown: decoded.Unknown}
	switch decoded.State {
	case subscription.DecodeComplete:
		e.Decoded = true
		e.Complete = decoded.Unknown == 0
	case subscription.DecodeEmpty:
		e.Decoded = true
		e.Complete = decoded.Unknown == 0
		e.Empty = e.Complete
	case subscription.DecodeIncomplete:
		e.Decoded = true
		e.Unknown = max(1, e.Unknown)
	case subscription.DecodeInvalid:
		e.Unknown = max(1, e.Unknown)
	default:
		e.Unknown = max(1, e.Unknown)
	}
	return e
}

func (e *SourceEvidence) unknown() {
	if e != nil {
		e.Unknown++
		e.Complete = false
		e.Empty = false
	}
}

func (e *SourceEvidence) rejected() {
	if e != nil {
		e.ConclusiveRejected++
	}
}

func (pctx *PipelineContext) unverified(ip netip.Addr) {
	if pctx.UnverifiedIPs == nil {
		pctx.UnverifiedIPs = make(map[netip.Addr]struct{})
	}
	pctx.UnverifiedIPs[ip] = struct{}{}
}

// A later trusted refusal settles an IP even if an earlier lookup failed.
func (pctx *PipelineContext) rejectedIP(ip netip.Addr) {
	delete(pctx.UnverifiedIPs, ip)
}
