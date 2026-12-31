package main

import (
	"sort"
	"strconv"
	"strings"
)

// A reader for the parts of Windows driver INF files that describe how a
// network card is set up.

type winInf struct {
	sections map[string][]string // lower-case section name -> lines
	strs     map[string]string
}

// winTarget is the Windows an INF is read for.
type winTarget struct {
	arch                string // x86, amd64 or arm64
	major, minor, build int
	server              bool
}

type infMatch struct {
	inf      *winInf
	section  string // install section as written in the models list
	id       string // the hardware identifier that matched
	desc     string
	provider string
}

func parseWinInf(data []byte) *winInf {
	f := &winInf{sections: map[string][]string{}, strs: map[string]string{}}
	section, pending := "", ""
	for _, line := range strings.Split(decodeXPDText(data), "\n") {
		line = strings.TrimSpace(stripXPDComment(line))
		if strings.HasSuffix(line, `\`) {
			pending += strings.TrimSuffix(line, `\`)
			continue
		}
		line, pending = pending+line, ""
		if line == "" {
			continue
		}
		if line[0] == '[' {
			if end := strings.IndexByte(line, ']'); end > 0 {
				section = strings.ToLower(strings.TrimSpace(line[1:end]))
				if _, ok := f.sections[section]; !ok {
					f.sections[section] = nil
				}
			}
			continue
		}
		f.sections[section] = append(f.sections[section], line)
	}
	// The unnumbered list is the fallback; English (0409) wins over others.
	for name, lines := range f.sections {
		if name != "strings" && name != "strings.0409" {
			continue
		}
		for _, l := range lines {
			if k, v, ok := strings.Cut(l, "="); ok {
				k = strings.ToLower(strings.TrimSpace(k))
				if _, have := f.strs[k]; !have || name == "strings.0409" {
					f.strs[k] = infUnquote(v)
				}
			}
		}
	}
	return f
}

func infUnquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

// expand replaces %name% by its text. Unknown names, such as the numbered
// folders in %12%, stay.
func (f *winInf) expand(s string) string {
	s = infUnquote(s)
	var out strings.Builder
	for {
		i := strings.IndexByte(s, '%')
		if i < 0 {
			break
		}
		j := strings.IndexByte(s[i+1:], '%')
		if j < 0 {
			break
		}
		name := s[i+1 : i+1+j]
		out.WriteString(s[:i])
		if name == "" {
			out.WriteByte('%')
		} else if v, ok := f.strs[strings.ToLower(name)]; ok {
			out.WriteString(v)
		} else {
			out.WriteString("%" + name + "%")
		}
		s = s[i+j+2:]
	}
	return out.String() + s
}

// fields splits a line at commas outside quotes.
func infFields(s string) []string {
	var out []string
	quoted, start := false, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			quoted = !quoted
		} else if s[i] == ',' && !quoted {
			out = append(out, strings.TrimSpace(s[start:i]))
			start = i + 1
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// get returns the value of "key = value" in a section.
func (f *winInf) get(section, key string) string {
	for _, l := range f.sections[strings.ToLower(section)] {
		if k, v, ok := strings.Cut(l, "="); ok && strings.EqualFold(f.expand(k), key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// all returns the fields of every "key = a, b" line in a section.
func (f *winInf) all(section, key string) [][]string {
	var out [][]string
	for _, l := range f.sections[strings.ToLower(section)] {
		if k, v, ok := strings.Cut(l, "="); ok && strings.EqualFold(strings.TrimSpace(k), key) {
			out = append(out, infFields(v))
		}
	}
	return out
}

// rank tells how well a models list such as NTamd64.10.0...22000 fits, or -1.
func (t winTarget) rank(decoration string) int {
	p := strings.Split(strings.ToLower(decoration), ".")
	score := 0
	switch p[0] {
	case "nt" + t.arch:
		score = 1
	case "nt", "":
		if t.arch != "x86" {
			return -1 // plain lists are for 32-bit Windows
		}
	default:
		return -1
	}
	num := func(i int) int {
		if i >= len(p) || p[i] == "" {
			return 0
		}
		n, err := strconv.ParseInt(p[i], 0, 32)
		if err != nil {
			return 0
		}
		return int(n)
	}
	major, minor, product, build := num(1), num(2), num(3), num(5)
	if major > t.major || major == t.major && (minor > t.minor || minor == t.minor && build > t.build) {
		return -1
	}
	if product != 0 && (product == 1) == t.server {
		return -1
	}
	if product != 0 {
		score += 2
	}
	return score + 4*(build+100000*(minor+16*major))
}

// match finds the entry for a card. The identifiers go from exact to general.
func (f *winInf) match(ids []string, t winTarget) *infMatch {
	type models struct {
		section, provider string
		rank              int
	}
	var lists []models
	for _, l := range f.sections["manufacturer"] {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			v = k
		}
		p := infFields(v)
		base := infUnquote(p[0])
		best := models{rank: -1, provider: f.expand(k)}
		for _, d := range append([]string{""}, p[1:]...) {
			name := base
			if d != "" {
				name += "." + d
			}
			if _, ok := f.sections[strings.ToLower(name)]; !ok {
				continue
			}
			if r := t.rank(d); r > best.rank {
				best.section, best.rank = name, r
			}
		}
		if best.rank >= 0 {
			lists = append(lists, best)
		}
	}
	sort.SliceStable(lists, func(i, j int) bool { return lists[i].rank > lists[j].rank })
	for _, id := range ids {
		for _, m := range lists {
			for _, l := range f.sections[strings.ToLower(m.section)] {
				k, v, ok := strings.Cut(l, "=")
				if !ok {
					continue
				}
				p := infFields(v)
				for _, have := range p[1:] {
					if strings.EqualFold(infUnquote(have), id) {
						return &infMatch{inf: f, section: infUnquote(p[0]), id: id, desc: f.expand(k), provider: m.provider}
					}
				}
			}
		}
	}
	return nil
}

// installSection adds the platform suffix Windows would pick.
func (m *infMatch) installSection(t winTarget) (name, ext string) {
	for _, e := range []string{".NT" + t.arch, ".NT"} {
		if _, ok := m.inf.sections[strings.ToLower(m.section+e)]; ok {
			return m.section + e, e
		}
	}
	return m.section, ""
}

// needsAdapterCx tells whether a network driver is built on Microsoft's driver
// framework. Those use NetAdapterCx, a second driver that must then be in
// memory as well.
func (f *winInf) needsAdapterCx() bool {
	for _, lines := range f.sections {
		for _, l := range lines {
			if l = strings.ToLower(l); strings.Contains(l, "netadaptercx") || strings.HasPrefix(l, "kmdfservice") {
				return true
			}
		}
	}
	return false
}

type infService struct{ name, section, file string }

// service returns the driver service of an install section.
func (m *infMatch) service(t winTarget) (infService, bool) {
	name, _ := m.installSection(t)
	for _, p := range m.inf.all(name+".Services", "AddService") {
		if len(p) < 3 || p[0] == "" {
			continue
		}
		flags, _ := strconv.ParseInt(strings.TrimSpace(p[1]), 0, 64)
		if flags&2 == 0 { // not the function driver
			continue
		}
		s := infService{name: m.inf.expand(p[0]), section: infUnquote(p[2])}
		bin := strings.ReplaceAll(m.inf.expand(m.inf.get(s.section, "ServiceBinary")), "/", `\`)
		s.file = bin[strings.LastIndexByte(bin, '\\')+1:]
		return s, s.name != "" && s.file != ""
	}
	return infService{}, false
}

type infReg struct {
	key, name string
	val       regVal
}

// addReg lists the values a section's AddReg lines set below HKR.
func (f *winInf) addReg(section string) []infReg {
	var out []infReg
	for _, names := range f.all(section, "AddReg") {
		for _, n := range names {
			for _, l := range f.sections[strings.ToLower(infUnquote(n))] {
				p := infFields(l)
				if len(p) < 3 || !strings.EqualFold(p[0], "HKR") {
					continue
				}
				r := infReg{key: strings.Trim(f.expand(p[1]), `\`), name: f.expand(p[2])}
				var flags int64
				if len(p) > 3 && p[3] != "" {
					flags, _ = strconv.ParseInt(f.expand(p[3]), 0, 64)
				}
				if flags&0x14 != 0 { // delete a value, or create only the key
					continue
				}
				var rest []string
				for i := 4; i < len(p); i++ {
					rest = append(rest, f.expand(p[i]))
				}
				first := strings.Join(rest, ",")
				if len(rest) > 0 {
					first = rest[0]
				}
				switch flags & 0xffff0001 {
				case 0:
					r.val = regVal{typ: regSZ, data: regText(first)}
				case 0x00020000:
					r.val = regVal{typ: regExpandSZ, data: regText(first)}
				case 0x00010000:
					r.val = regVal{typ: regMultiSZ, data: regMulti(rest)}
				case 0x00010001:
					n, err := strconv.ParseInt(strings.TrimSpace(first), 0, 64)
					if err != nil {
						continue
					}
					r.val = regVal{typ: regDWORD, data: regDword(uint32(n))}
				case 1:
					b := []byte{}
					for _, x := range rest {
						n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(x)), "0x"), 16, 8)
						if err != nil {
							break
						}
						b = append(b, byte(n))
					}
					r.val = regVal{typ: regBinary, data: b}
				default:
					continue
				}
				out = append(out, r)
			}
		}
	}
	return out
}
