package main

import (
	"regexp"
	"strings"
)

// Windows 10 and 11 Setup stops with "Windows cannot read the <ProductKey>
// setting" when an answer file has no key and the media holds retail editions.
// These are Microsoft's generic keys, the ones Setup itself uses when a key is
// skipped. They only select the edition: they never activate Windows.
var genericSetupKeys = map[string]string{
	"core":                     "YTMG3-N6DKC-DKB77-7M9GH-8HVX7",
	"coren":                    "4CPRK-NM3K3-X6XXQ-RXX86-WXCHW",
	"coresinglelanguage":       "BT79Q-G7N6G-PGBYW-4YWX6-6F4BT",
	"professional":             "VK7JG-NPHTM-C97JM-9MPGT-3V66T",
	"professionaln":            "2B87N-8KFHP-DKV6R-Y2C8J-PKCKT",
	"professionaleducation":    "8PTT6-RNW4C-6V7J2-C2D3X-MHBPB",
	"professionaleducationn":   "GJTYN-HDMQY-FRR76-HVGC7-QPF8P",
	"professionalworkstation":  "DXG7C-N36C4-C4HTG-X4T3X-2YV77",
	"professionalworkstationn": "WYPNQ-8C467-V2W6J-TX4WX-WT2RQ",
	"education":                "YNMGQ-8RYV3-4PGQ3-C8XTP-7CFBY",
	"educationn":               "84NGF-MHBT6-FXBX8-QWJK7-DRR8H",
}

var (
	reWIMImage   = regexp.MustCompile(`(?is)<IMAGE\s+INDEX="(\d+)"\s*>(.*?)</IMAGE>`)
	reWIMEdition = regexp.MustCompile(`(?is)<EDITIONID>\s*([^<\s]+)\s*</EDITIONID>`)
)

// genericSetupKey returns the generic key for one edition described by an
// install.wim's XML. Index 0 means the first edition, as on the page. It is ""
// for Windows before 10, Windows Server, and editions that only come on volume
// or evaluation media, which install without a key.
func genericSetupKey(wimXML, index string) string {
	if index == "0" {
		index = "1"
	}
	for _, g := range reWIMImage.FindAllStringSubmatch(wimXML, -1) {
		if g[1] != index {
			continue
		}
		e := reWIMEdition.FindStringSubmatch(g[2])
		if e == nil || firstWIMNumber(reMajor, g[2]) < 10 {
			return ""
		}
		return genericSetupKeys[strings.ToLower(e[1])]
	}
	return ""
}
