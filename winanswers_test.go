package main

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestMediaLanguage(t *testing.T) {
	one := `<LANGUAGES><LANGUAGE>en-GB</LANGUAGE><FALLBACK LANGUAGE="en-GB">en-US</FALLBACK><DEFAULT>en-GB</DEFAULT></LANGUAGES>`
	two := `<LANGUAGES><LANGUAGE>de-DE</LANGUAGE><LANGUAGE>fr-FR</LANGUAGE><DEFAULT>de-DE</DEFAULT></LANGUAGES>`
	for _, c := range [][3]string{{one, "en-US", "en-GB"}, {one, "en-gb", "en-GB"}, {two, "fr-fr", "fr-FR"}, {two, "en-US", "de-DE"}, {"<WIM/>", "en-US", ""}} {
		if got := mediaLanguage(c[0], c[1]); got != c[2] {
			t.Errorf("want %s: %q, expected %q", c[1], got, c[2])
		}
	}
}

func TestInputLocale(t *testing.T) {
	for _, c := range [][3]string{
		{"00000809", "", "0809:00000809"}, {"00010409", "", "0409:00010409"},
		{"d0010409", "00020409", "0409:00020409"}, {"00000411", "", ""}, {"", "", ""}, {"junk", "", ""},
	} {
		if got := inputLocale(c[0], c[1]); got != c[2] {
			t.Errorf("%v: %q", c, got)
		}
	}
}

func TestUnattendRegion(t *testing.T) {
	sys := systemRegion{Locale: "en-GB", Keyboard: "0809:00000809", TimeZone: "GMT Standard Time"}
	im := &Image{Mode: "wimboot", Unattend: &Unattend{On: true, Locale: currentSystem, TimeZone: currentSystem}}
	filled := withMediaAnswers(im, nil, sys)
	filled.Unattend.uiLanguage = "de-DE"
	for name, doc := range unattendedFiles(filled, nil) {
		d := xml.NewDecoder(strings.NewReader(doc))
		for {
			if _, err := d.Token(); err == io.EOF {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		setup, first, ok := strings.Cut(doc, `pass="oobeSystem"`)
		if !ok {
			t.Fatal("no oobeSystem pass")
		}
		for part, s := range map[string]string{"Setup": setup, "first start": first} {
			for _, want := range []string{"<InputLocale>0809:00000809<", "<SystemLocale>en-GB<", "<UserLocale>en-GB<", "<UILanguage>de-DE<"} {
				if !strings.Contains(s, want) {
					t.Errorf("%s, %s: %s is missing", name, part, want)
				}
			}
		}
		if !strings.Contains(doc, "<TimeZone>GMT Standard Time<") || strings.Contains(doc, ">current<") {
			t.Errorf("%s: wrong time zone:\n%s", name, doc)
		}
	}
	if im.Unattend.Locale != currentSystem || im.Unattend.keyboard != "" {
		t.Error("the saved answers were changed")
	}
	// Nothing known about this computer: the usual defaults.
	if doc := renderUnattend(withMediaAnswers(im, nil, systemRegion{}), true, nil); !strings.Contains(doc, "<UserLocale>en-US<") || !strings.Contains(doc, "<TimeZone>UTC<") {
		t.Error("no fallback for an unknown region")
	}
}
