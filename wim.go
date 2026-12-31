package main

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Windows install media carries its real product information in the XML
// metadata at the end of sources/install.wim (or install.esd). Reading that
// turns a DVD label such as "CCCOMA_X64FRE_EN-US_DV9" into the name people
// actually recognise: "Windows 10 x64 Version 1809".

type wimMeta struct {
	Major, Minor int
	Build, SP    int
	Arch         int // WIM architecture: 0 = x86, 5 = ARM, 9 = x64, 12 = ARM64
	Server       bool
}

// archName maps the WIM architecture number to the name Windows answer files
// use. Unknown values give "" (the caller then assumes amd64).
func archName(n int) string {
	switch n {
	case 0:
		return "x86"
	case 9:
		return "amd64"
	case 12:
		return "arm64"
	}
	return ""
}

// windowsArch reads the architecture of Windows install media.
func windowsArch(i *isoFS) string {
	if m, ok := readWIMMeta(i); ok {
		return archName(m.Arch)
	}
	return ""
}

var wimXMLNames = []string{"sources/install.wim", "sources/install.esd", "sources/boot.wim"}

var (
	reWindowsBlock = regexp.MustCompile(`(?is)<WINDOWS>(.*?)</WINDOWS>`)
	reWIMNumber    = func(tag string) *regexp.Regexp {
		return regexp.MustCompile(`(?is)<` + tag + `>(\d+)</` + tag + `>`)
	}
	reArch   = reWIMNumber("ARCH")
	reMajor  = reWIMNumber("MAJOR")
	reMinor  = reWIMNumber("MINOR")
	reBuild  = reWIMNumber("BUILD")
	reServer = regexp.MustCompile(`(?is)<INSTALLATIONTYPE>\s*Server\s*</INSTALLATIONTYPE>`)
)

// windowsName returns the operating system name for a Windows image, or "" if
// the media does not have readable metadata.
func windowsName(i *isoFS) string {
	m, ok := readWIMMeta(i)
	if !ok {
		return ""
	}
	return m.displayName()
}

func readWIMMeta(i *isoFS) (wimMeta, bool) {
	for _, name := range wimXMLNames {
		e, ok := i.lookup(name)
		if !ok {
			continue
		}
		if m, ok := wimMetaFromISO(i, e); ok {
			return m, true
		}
	}
	return wimMeta{}, false
}

// wimMetaFromISO reads the XML resource described by the WIM header. WIM
// resource descriptors are 24 bytes: a 56-bit size, an 8-bit flag byte, the
// file offset, and the original size. The XML is stored uncompressed, so it
// can be read directly.
func wimMetaFromISO(i *isoFS, e isoEntry) (wimMeta, bool) {
	for _, s := range wimXMLFromISO(i, e) {
		if m, ok := parseWIMXML(s); ok {
			return m, true
		}
	}
	return wimMeta{}, false
}

func wimXMLFromISO(i *isoFS, e isoEntry) []string {
	r, err := i.reader(e)
	if err != nil {
		return nil
	}
	hdr := make([]byte, 0xd0)
	if _, err := r.ReadAt(hdr, 0); err != nil {
		return nil
	}
	if !bytes.HasPrefix(hdr, []byte("MSWIM\x00\x00\x00")) {
		return nil
	}
	var out []string
	size := uint64(e.length())
	for n := 0; n < 4; n++ {
		at := 0x30 + n*24
		if at+24 > len(hdr) {
			break
		}
		sz := binary.LittleEndian.Uint64(hdr[at:]) & 0x00ffffffffffffff
		off := binary.LittleEndian.Uint64(hdr[at+8:])
		if sz == 0 || off == 0 || off >= size {
			continue
		}
		if sz > 1<<20 { // the XML is a few KB; ignore nonsense values
			sz = 1 << 20
		}
		if off+sz > size {
			sz = size - off
		}
		data := make([]byte, sz)
		got, _ := r.ReadAt(data, int64(off))
		data = data[:got]
		if looksLikeWIMXML(data) {
			out = append(out, decodeWIMXML(data))
		}
	}
	return out
}

func looksLikeWIMXML(b []byte) bool {
	return bytes.HasPrefix(b, []byte{0xff, 0xfe}) ||
		bytes.HasPrefix(b, []byte{0xfe, 0xff}) ||
		bytes.HasPrefix(b, []byte("<WIM")) ||
		bytes.HasPrefix(b, []byte("<?xml"))
}

func decodeWIMXML(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0xff, 0xfe}):
		b = b[2:]
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	case bytes.HasPrefix(b, []byte{0xfe, 0xff}):
		b = b[2:]
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.BigEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

func parseWIMXML(s string) (wimMeta, bool) {
	var m wimMeta
	block := s
	if g := reWindowsBlock.FindStringSubmatch(s); g != nil {
		block = g[1]
	}
	m.Arch = firstWIMNumber(reArch, block)
	m.Major = firstWIMNumber(reMajor, block)
	m.Minor = firstWIMNumber(reMinor, block)
	m.Build = firstWIMNumber(reBuild, block)
	m.Server = reServer.MatchString(block)
	if m.Build == 0 && m.Major == 0 {
		return wimMeta{}, false
	}
	return m, true
}

func firstWIMNumber(re *regexp.Regexp, s string) int {
	if g := re.FindStringSubmatch(s); g != nil {
		n, _ := strconv.Atoi(g[1])
		return n
	}
	return 0
}

// Win10 and Win11 use marketing names for their builds; people know "1809",
// not "17763". Newer builds fall back to "Build 26120".
var windowsReleaseNames = map[int]string{
	10240: "1507",
	10586: "1511",
	14393: "1607",
	15063: "1703",
	16299: "1709",
	17134: "1803",
	17763: "1809",
	18362: "1903",
	18363: "1909",
	19041: "2004",
	19042: "20H2",
	19043: "21H1",
	19044: "21H2",
	19045: "22H2",
	22000: "21H2",
	22621: "22H2",
	22631: "23H2",
	26100: "24H2",
}

var serverReleaseNames = map[int]string{
	9200:  "2012",
	9600:  "2012 R2",
	14393: "2016",
	17763: "2019",
	20348: "2022",
	26100: "2025",
}

func wimArchName(arch int) string {
	switch arch {
	case 0:
		return "x86"
	case 5:
		return "ARM"
	case 9:
		return "x64"
	case 12:
		return "ARM64"
	}
	return ""
}

func (m wimMeta) displayName() string {
	if m.Build == 0 && m.Major == 0 {
		return ""
	}
	parts := []string{}
	switch {
	case m.Server:
		family := "Windows Server"
		if year := serverReleaseNames[m.Build]; year != "" {
			family += " " + year
		}
		parts = append(parts, family)
	case m.Build >= 22000:
		parts = append(parts, "Windows 11")
	case m.Build >= 10240:
		parts = append(parts, "Windows 10")
	case m.Build == 9600:
		parts = append(parts, "Windows 8.1")
	case m.Build == 9200:
		parts = append(parts, "Windows 8")
	case m.Build >= 7600:
		parts = append(parts, "Windows 7")
	case m.Build >= 6000:
		parts = append(parts, "Windows Vista")
	case m.Major >= 6:
		parts = append(parts, "Windows")
	default:
		return ""
	}
	if arch := wimArchName(m.Arch); arch != "" {
		parts = append(parts, arch)
	}
	if m.Server {
		if serverReleaseNames[m.Build] == "" && m.Build > 0 {
			parts = append(parts, "Build "+strconv.Itoa(m.Build))
		}
	} else if m.Build >= 10240 {
		if rel := windowsReleaseNames[m.Build]; rel != "" {
			parts = append(parts, "Version "+rel)
		} else if m.Build > 0 {
			parts = append(parts, "Build "+strconv.Itoa(m.Build))
		}
	} else if m.Build >= 7600 && m.Build < 9200 {
		if m.Build >= 7601 {
			parts = append(parts, "SP"+strconv.Itoa(m.Build-7600))
		}
	} else if m.Build == 6002 {
		parts = append(parts, "SP2")
	} else if m.Build == 6001 {
		parts = append(parts, "SP1")
	}
	return strings.Join(parts, " ")
}

// looksAutoName reports whether an image name still looks like a DVD label
// rather than a name somebody chose. Windows media labels are upper case.
func looksAutoName(s string) bool {
	if s == "" || s != strings.ToUpper(s) {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == ' ' || r == '_' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return false
		}
	}
	return true
}
