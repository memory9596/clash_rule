package main

import (
	"net/netip"
	"slices"
)

// These thresholds apply only to additions. They never promote a relay to
// cnBackbone or remove a prefix accepted by matchRules.
const (
	maxPathASNs     = 5 // Count both the origin and the backbone.
	minCollectors   = 2
	minPeerASNs     = 3
	minOtherOrigins = 2
)

// Walk the AS_PATH backwards from the origin (e.g. AS17969 -> AS146788 -> AS4134).
// Stop at the first backbone. ASes closer to the collector need not be in CN.
func rootedSuffix(path []uint32) []uint32 {
	for i := len(path) - 1; i >= 0 && len(path)-i <= maxPathASNs; i-- {
		asn := path[i]
		if cnIntl[asn] || asn == 9929 || slices.Contains(path[i+1:], asn) {
			return nil
		}
		if cnBackbone[asn] {
			if len(path)-i < 3 { // Require a relay between the backbone and the origin.
				return nil
			}
			return path[i:]
		}
		if !cnTag[asn] {
			return nil
		}
	}
	return nil
}

// All observations of a prefix must agree on the origin and its immediate upstream.
type relayEvidence struct {
	origin, upstream uint32
	views            map[string]map[uint32][]uint32 // collector -> peer ASN -> backbone-to-origin path
}

func (e *relayEvidence) observe(site string, peer uint32, path []uint32) bool {
	suffix := rootedSuffix(path)
	if peer == 0 || suffix == nil {
		return false
	}
	origin, upstream := path[len(path)-1], path[len(path)-2]
	if e.views == nil {
		e.origin, e.upstream = origin, upstream
		e.views = make(map[string]map[uint32][]uint32)
	} else if e.origin != origin || e.upstream != upstream {
		return false
	}

	if e.views[site] == nil {
		e.views[site] = make(map[uint32][]uint32)
	}
	// Sessions from the same peer at one collector count once and must agree.
	if prev := e.views[site][peer]; prev != nil && !slices.Equal(prev, suffix) {
		return false
	}
	e.views[site][peer] = suffix
	return true
}

func (e *relayEvidence) enoughViews() bool {
	if e == nil || len(e.views) < minCollectors {
		return false
	}
	peers := make(map[uint32]bool)
	for _, site := range e.views {
		for peer := range site {
			peers[peer] = true // Count a peer ASN only once across collectors.
			if len(peers) >= minPeerASNs {
				return true
			}
		}
	}
	return false
}

// Prefixes accepted by the original rules can also corroborate a relay.
// Count each origin once per upstream and address family, regardless of how
// many prefixes it announces.
func (r *routeTable) addRelays() {
	type group struct {
		upstream uint32
		ipv6     bool
	}
	groups := make(map[group]map[uint32][]netip.Prefix)
	for prefix, evidence := range r.relays {
		if !evidence.enoughViews() {
			continue
		}
		key := group{evidence.upstream, prefix.Addr().Is6()}
		if groups[key] == nil {
			groups[key] = make(map[uint32][]netip.Prefix)
		}
		byOrigin := groups[key]
		byOrigin[evidence.origin] = append(byOrigin[evidence.origin], prefix)
	}
	for _, byOrigin := range groups {
		if len(byOrigin)-1 < minOtherOrigins { // Exclude the origin being evaluated.
			continue
		}
		for _, prefixes := range byOrigin {
			for _, prefix := range prefixes {
				r.add(prefix)
			}
		}
	}
}
