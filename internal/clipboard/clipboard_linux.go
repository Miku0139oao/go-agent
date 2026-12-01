//go:build linux

package clipboard

import (
	"context"
	"os/exec"
)

// ReadImage reads the clipboard through wl-paste (Wayland) or xclip (X11).
// Both are commonly installed; a friendly error is returned when neither can
// produce an image.
func ReadImage(ctx context.Context) (Image, error) {
	attempts := [][]string{
		{"wl-paste", "--no-newline", "--type", "image/png"},
		{"xclip", "-selection", "clipboard", "-t", "image/png", "-o"},
	}
	for _, attempt := range attempts {
		if _, err := exec.LookPath(attempt[0]); err != nil {
			continue
		}
		out, err := exec.CommandContext(ctx, attempt[0], attempt[1:]...).Output()
		if err == nil && len(out) > 8 {
			return Image{MIMEType: "image/png", Filename: "clipboard.png", Data: out}, nil
		}
	}
	return Image{}, ErrNoImage
}
