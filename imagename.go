package main

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxImageName = 100

// detectedName is the name Bootbeam read from the media. Anything that guesses
// from the name (install method, best Windows PE) must use it, so that renaming
// an image never changes how it boots.
func (im *Image) detectedName() string {
	if im.AutoName != "" {
		return im.AutoName
	}
	return im.Name
}

// setDetectedName records a newly detected name without replacing the user's.
func (im *Image) setDetectedName(name string) {
	if im.AutoName != "" {
		im.AutoName = name
		return
	}
	im.Name = name
}

// renameImageLocked gives an image the user's name, or its detected name again
// when name is empty. The caller holds a.mu.
func (a *App) renameImageLocked(im *Image, name string) error {
	name = strings.TrimSpace(name)
	detected := im.detectedName()
	if name == "" {
		name = detected
	}
	if name == im.Name {
		return nil
	}
	if utf8.RuneCountInString(name) > maxImageName {
		return errors.New("the name can be at most 100 characters long")
	}
	if strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("the name contains characters that cannot be shown")
	}
	if name != detected {
		// Computers are matched to the image they boot by its name.
		for _, other := range a.st.Images {
			if other != im && strings.EqualFold(other.Name, name) {
				return errors.New("another image already has this name")
			}
		}
	}
	for _, c := range a.clients {
		if c.Image == im.Name {
			c.Image = name
		}
	}
	im.Name = name
	im.AutoName = ""
	if name != detected {
		im.AutoName = detected
	}
	return nil
}
