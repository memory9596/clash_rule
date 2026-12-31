package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
)

const apnicURL = "https://ftp.apnic.net/stats/apnic/delegated-apnic-extended-latest"

// APNIC registration is required for relay additions, but is never enough
// on its own and does not affect prefixes accepted by the original rules.
type cnAllocations []netip.Prefix

func loadAPNIC(path string) (cnAllocations, error) {
	if err := downloadFile(apnicURL, path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseAPNIC(f)
}

func parseAPNIC(r io.Reader) (cnAllocations, error) {
	blocks := make(map[string]struct{})
	s := bufio.NewScanner(r)
	for s.Scan() {
		f := strings.Split(s.Text(), "|")
		if len(f) < 7 || f[1] != "CN" || (f[2] != "ipv4" && f[2] != "ipv6") ||
			(f[6] != "allocated" && f[6] != "assigned") {
			continue
		}
		addr, err := netip.ParseAddr(f[3])
		value, numErr := strconv.ParseUint(f[4], 10, 64)
		if err != nil || numErr != nil || value == 0 || addr.Is4() != (f[2] == "ipv4") {
			return nil, fmt.Errorf("invalid APNIC record: %s", s.Text())
		}
		if addr.Is6() { // For IPv6, the value is a prefix length.
			if value > 128 {
				return nil, fmt.Errorf("invalid APNIC IPv6 length: %d", value)
			}
			prefix := netip.PrefixFrom(addr, int(value))
			if prefix != prefix.Masked() {
				return nil, fmt.Errorf("unaligned APNIC IPv6 prefix: %s", prefix)
			}
			blocks[prefix.String()] = struct{}{}
			continue
		}

		// IPv4 records specify an address count. Split the range into aligned CIDRs.
		ip := addr.As4()
		start := uint64(binary.BigEndian.Uint32(ip[:]))
		if value > 1<<32-start {
			return nil, fmt.Errorf("invalid APNIC IPv4 range: %s", s.Text())
		}
		for value > 0 {
			power := min(bits.TrailingZeros64(start), bits.Len64(value)-1)
			binary.BigEndian.PutUint32(ip[:], uint32(start))
			blocks[netip.PrefixFrom(netip.AddrFrom4(ip), 32-power).String()] = struct{}{}
			start += 1 << power
			value -= 1 << power
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("no CN allocations in APNIC data")
	}
	return aggregatePrefixes(blocks), nil
}

// Adjacent allocations have already been merged. Check that a single block
// covers the entire BGP prefix, not just its first address.
func (cn cnAllocations) covers(p netip.Prefix) bool {
	i := sort.Search(len(cn), func(i int) bool { return cn[i].Addr().Compare(p.Addr()) > 0 })
	return i > 0 && cn[i-1].Bits() <= p.Bits() && cn[i-1].Contains(p.Addr())
}
