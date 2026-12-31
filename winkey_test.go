package main

import (
	"strings"
	"testing"
)

func TestGenericSetupKey(t *testing.T) {
	image := func(index, edition, major string) string {
		return `<IMAGE INDEX="` + index + `"><NAME>x</NAME><WINDOWS><EDITIONID>` + edition + `</EDITIONID><VERSION><MAJOR>` + major + `</MAJOR></VERSION></WINDOWS></IMAGE>`
	}
	xml := "<WIM>" + image("1", "Core", "10") + image("6", "Professional", "10") + image("7", "Enterprise", "10") + image("8", "Professional", "6") + "</WIM>"
	for index, want := range map[string]string{
		"0": genericSetupKeys["core"], "1": genericSetupKeys["core"], "6": genericSetupKeys["professional"],
		"7": "", "8": "", "9": "",
	} {
		if got := genericSetupKey(xml, index); got != want {
			t.Errorf("index %s: %q, want %q", index, got, want)
		}
	}
	im := &Image{Mode: "wimboot", Unattend: &Unattend{On: true, ProductKey: "OWN-KEY"}}
	if !strings.Contains(renderUnattend(withMediaAnswers(im, nil, systemRegion{}), true, nil), "<Key>OWN-KEY</Key>") {
		t.Error("the user's own key was not kept")
	}
}
