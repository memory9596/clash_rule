package main

import (
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"

	"github.com/osrg/gobgp/v3/pkg/packet/bgp"
	"github.com/osrg/gobgp/v3/pkg/packet/mrt"
)

type routeTable struct {
	v4, v6 map[string]struct{}
	cn     cnAllocations
	relays map[netip.Prefix]*relayEvidence // Missing: unseen. Nil: a conflicting observation ruled out this prefix.
}

func newRouteTable(cn cnAllocations) *routeTable {
	return &routeTable{
		v4:     make(map[string]struct{}),
		v6:     make(map[string]struct{}),
		cn:     cn,
		relays: make(map[netip.Prefix]*relayEvidence),
	}
}

func (r *routeTable) add(p netip.Prefix) {
	if p.Addr().Is4() {
		r.v4[p.String()] = struct{}{}
	} else {
		r.v6[p.String()] = struct{}{}
	}
}

func (r *routeTable) processRIB(site string, peers []*mrt.Peer, rib *mrt.Rib) {
	prefix, err := netip.ParsePrefix(rib.Prefix.String())
	if err != nil || prefix.Bits() == 0 {
		return
	}
	prefix = prefix.Masked()
	var candidate *relayEvidence
	if rib.RouteFamily == bgp.RF_IPv4_UC || rib.RouteFamily == bgp.RF_IPv6_UC {
		var seen bool
		candidate, seen = r.relays[prefix]
		if !seen && r.cn.covers(prefix) {
			candidate = &relayEvidence{}
			r.relays[prefix] = candidate
		}
	}

	matched := false
	for _, entry := range rib.Entries {
		var asPath *bgp.PathAttributeAsPath
		originType := uint8(255)
		for _, attr := range entry.PathAttributes {
			switch a := attr.(type) {
			case *bgp.PathAttributeOrigin:
				originType = a.Value
			case *bgp.PathAttributeAsPath:
				asPath = a
			}
		}
		isIGP := originType == bgp.BGP_ORIGIN_ATTR_TYPE_IGP
		isIncomplete := originType == bgp.BGP_ORIGIN_ATTR_TYPE_INCOMPLETE
		var path []uint32
		if asPath != nil && (isIGP || (candidate != nil && isIncomplete)) {
			path = cleanPath(extractASList(asPath))
		}

		// Any matching IGP path is sufficient, regardless of the relay checks below.
		if !matched && isIGP && matchRules(path, prefix.Addr().Is6()) {
			r.add(prefix)
			matched = true
		}

		// Consider both IGP and INCOMPLETE for additions. Never join paths across
		// an AS_SET. One conflicting observation rules out the prefix for this run.
		if candidate != nil {
			if asPath == nil || len(asPath.Value) != 1 || int(entry.PeerIndex) >= len(peers) ||
				!candidate.observe(site, peers[entry.PeerIndex].AS, path) {
				r.relays[prefix] = nil
				candidate = nil
			}
		}
		if matched && candidate == nil {
			break
		}
	}
}

func (r *routeTable) processMRTFile(site, path string) error {
	fmt.Printf("Processing: %s\n", path)
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	input := bufio.NewReader(file)
	magic, err := input.Peek(2)
	if err != nil {
		return err
	}
	var src io.Reader = input
	switch string(magic) {
	case "\x1f\x8b":
		zr, err := gzip.NewReader(input)
		if err != nil {
			return err
		}
		defer zr.Close()
		src = zr
	case "BZ":
		src = bzip2.NewReader(input)
	}

	br := bufio.NewReaderSize(src, 1<<20)
	var peers []*mrt.Peer
	var h mrt.MRTHeader
	var header [12]byte
	var body []byte
	var count, skipped int
	for {
		if _, err := io.ReadFull(br, header[:]); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		if err := h.DecodeFromBytes(header[:]); err != nil {
			return err
		}
		if h.Len > 64<<20 {
			return fmt.Errorf("invalid MRT record size: %d", h.Len)
		}
		if cap(body) < int(h.Len) {
			body = make([]byte, h.Len)
		}
		body = body[:h.Len]
		if _, err := io.ReadFull(br, body); err != nil {
			return err
		}
		msg, err := mrt.ParseMRTBody(&h, body)
		if err != nil {
			skipped++
			continue
		}
		switch v := msg.Body.(type) {
		case *mrt.PeerIndexTable:
			peers = v.Peers
		case *mrt.Rib:
			count++
			r.processRIB(site, peers, v)
		}
	}
	if count == 0 || skipped > count/100 {
		return fmt.Errorf("invalid MRT snapshot: %d RIBs, %d skipped", count, skipped)
	}
	return nil
}

// Only the trailing run of AS_SEQUENCE segments establishes origin and upstream.
func extractASList(asPath *bgp.PathAttributeAsPath) []uint32 {
	var path []uint32
	for _, param := range asPath.Value {
		seq, ok := param.(*bgp.As4PathParam)
		if !ok || seq.Type != bgp.BGP_ASPATH_ATTR_TYPE_SEQ || len(seq.AS) == 0 {
			path = path[:0]
			continue
		}
		path = append(path, seq.AS...)
	}
	return path
}

// Compact the copy returned by extractASList in place. Remove consecutive
// prepends but keep nonconsecutive repeats for loop detection.
func cleanPath(p []uint32) []uint32 {
	return slices.Compact(p)
}
