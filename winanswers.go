package main

import (
	"regexp"
	"strconv"
	"strings"
)

// currentSystem, saved as the region or time zone of an automatic install,
// means "the same as the computer Bootbeam runs on". It is looked up each time
// an answer file is served.
const currentSystem = "current"

// systemRegion is what the computer running Bootbeam uses. Empty values are
// unknown.
type systemRegion struct {
	Locale   string `json:"locale"`   // such as en-GB
	Keyboard string `json:"keyboard"` // such as 0809:00000809
	TimeZone string `json:"timeZone"` // Windows name, such as GMT Standard Time
}

func normalizeCurrent(s string) string {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, currentSystem) || strings.EqualFold(s, "current system") {
		return currentSystem
	}
	return s
}

// withMediaAnswers returns the image with the answers filled in that depend on
// the media or on this computer: a generic key when the product key was left
// blank, a display language the media really has, and the Current system
// values. The saved image is not changed.
func withMediaAnswers(im *Image, iso *isoFS, sys systemRegion) *Image {
	if im == nil || im.Unattend == nil || !im.Unattend.On {
		return im
	}
	c, u := *im, *im.Unattend
	c.Unattend = &u
	if normalizeCurrent(u.Locale) == currentSystem {
		u.Locale, u.keyboard = sys.Locale, sys.Keyboard
	}
	if normalizeCurrent(u.TimeZone) == currentSystem {
		u.TimeZone = sys.TimeZone
	}
	if iso == nil {
		return &c
	}
	for _, name := range []string{"sources/install.wim", "sources/install.esd", "sources/install.swm"} {
		e, ok := iso.lookup(name)
		if !ok {
			continue
		}
		for _, x := range wimXMLFromISO(iso, e) {
			if strings.TrimSpace(u.ProductKey) == "" {
				u.ProductKey = genericSetupKey(x, strconv.Itoa(u.Index))
			}
			if u.uiLanguage == "" {
				u.uiLanguage = mediaLanguage(x, u.Locale)
			}
		}
	}
	return &c
}

var (
	reWIMLanguage    = regexp.MustCompile(`(?is)<LANGUAGE>\s*([^<\s]+)\s*</LANGUAGE>`)
	reWIMDefaultLang = regexp.MustCompile(`(?is)<LANGUAGES>.*?<DEFAULT>\s*([^<\s]+)\s*</DEFAULT>`)
)

// mediaLanguage picks the display language for Setup and Windows. Setup stops
// at its language page when the answer file names one the media does not have,
// for example en-US on an English International (en-GB) ISO. So the wanted
// language is used only if it is there, and the media's own otherwise.
func mediaLanguage(wimXML, want string) string {
	first := ""
	for _, g := range reWIMLanguage.FindAllStringSubmatch(wimXML, -1) {
		if strings.EqualFold(g[1], want) {
			return g[1]
		}
		if first == "" {
			first = g[1]
		}
	}
	if g := reWIMDefaultLang.FindStringSubmatch(wimXML); g != nil {
		return g[1]
	}
	return first
}

// inputLocale turns a keyboard entry of the Windows registry into the
// "language:layout" form answer files use. preload is the entry (its last four
// digits are the language) and substitute the layout that replaces it, if any.
// Languages typed through an input method have no such form and give "", which
// leaves the keyboard to the region.
func inputLocale(preload, substitute string) string {
	layout := preload
	if substitute != "" {
		layout = substitute
	}
	if !reKeyboardID.MatchString(preload) || !reKeyboardID.MatchString(layout) {
		return ""
	}
	lang := strings.ToLower(preload[4:])
	switch lang[2:] {
	case "04", "11", "12": // Chinese, Japanese, Korean
		return ""
	}
	return lang + ":" + strings.ToLower(layout)
}

var reKeyboardID = regexp.MustCompile(`^[0-9A-Fa-f]{8}$`)
