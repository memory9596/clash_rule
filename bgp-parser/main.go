package main

import (
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

var collectors = []string{"rrc14", "rrc21", "rrc12", "rrc23"}

func main() {
	start := time.Now()
	if err := updateASNData(); err != nil {
		log.Fatal(err)
	}
	dataDir := "./data"
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Fatal(err)
	}

	cn, err := loadAPNIC(filepath.Join(dataDir, "delegated-apnic-extended-latest"))
	if err != nil {
		fmt.Printf("Warning: APNIC unavailable, using original rules only: %v\n", err)
	}
	routes := newRouteTable(cn)
	// Read one snapshot per collector so stale files cannot cast extra votes.
	for i, site := range collectors {
		url := "https://data.ris.ripe.net/" + site + "/latest-bview.gz"
		path := filepath.Join(dataDir, fmt.Sprintf("%03d_%s_latest-bview.gz", i+1, site))
		if err := downloadFile(url, path); err != nil {
			log.Fatalf("%s: %v", site, err)
		}
		if err := routes.processMRTFile(site, path); err != nil {
			log.Fatalf("%s: %v", site, err)
		}
	}

	// Supplement the original matches only after processing all collectors.
	v4Routes, v6Routes := routes.v4, routes.v6
	before4, before6 := len(v4Routes), len(v6Routes)
	routes.addRelays()
	fmt.Printf("Relay additions before aggregation: V4: %d, V6: %d\n", len(v4Routes)-before4, len(v6Routes)-before6)

	if err := fetchCNIXPrefixes(v4Routes, v6Routes); err != nil {
		fmt.Printf("Warning: failed to fetch IX prefixes: %v\n", err)
	}

	v4Final := aggregatePrefixes(v4Routes)
	v6Final := aggregatePrefixes(v6Routes)

	writePrefixesToFile("chnroutes.txt", v4Final)
	writePrefixesToFile("chnroutes6.txt", v6Final)

	var combined []netip.Prefix
	combined = append(combined, v4Final...)
	combined = append(combined, v6Final...)
	writePrefixesToFile("cn.list", combined)

	fmt.Printf("Task Complete. V4: %d, V6: %d\n", len(v4Final), len(v6Final))
	fmt.Printf("Total execution time: %s\n", time.Since(start))
}
