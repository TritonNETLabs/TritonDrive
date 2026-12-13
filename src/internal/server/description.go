package server

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxVolumeDescription is how many characters a volume's description may
// hold.
const MaxVolumeDescription = 500

// VolumeDescription tidies a volume's description: line ends become \n,
// and spaces and blank lines around it go. ErrInvalid when it is too long
// or holds control characters other than line ends and tabs.
func VolumeDescription(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if !utf8.ValidString(text) {
		return "", invalid("a description must be text")
	}
	if n := utf8.RuneCountInString(text); n > MaxVolumeDescription {
		return "", invalid("a description can be up to %d characters; this one has %d", MaxVolumeDescription, n)
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", invalid("a description can't hold control characters")
		}
	}
	return text, nil
}

// SetVolumeDescription changes a volume's description, a note for
// administrators about what it holds; "" removes it. It is kept with the
// volume in the pool, so an imported pool has it too.
func (s *Server) SetVolumeDescription(ctx context.Context, name, text string) error {
	text, err := VolumeDescription(text)
	if err != nil {
		return err
	}
	f, err := s.FS()
	if err != nil {
		return err
	}
	was, err := s.volumeInfo(ctx, f, name)
	if err != nil {
		return err
	}
	if was.Description == text {
		s.unchanged(ctx)
		return nil
	}
	if err := f.SetDescription(ctx, name, text); err != nil {
		return err
	}
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.describe", Text: "Changed volume " + name + "'s description.",
		Changes: []Change{{What: "Description", From: textOr(was.Description, "none"), To: textOr(text, "none")}}})
	return nil
}

// textOr says a text, or none when it is empty.
func textOr(text, none string) string {
	if text == "" {
		return none
	}
	return text
}
