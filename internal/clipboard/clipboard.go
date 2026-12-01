// Package clipboard reads image data from the system clipboard using only the
// standard library and per-OS system tools. It never requires CGO.
package clipboard

import "errors"

// Image is one image read from the clipboard, always PNG-encoded.
type Image struct {
	MIMEType string
	Filename string
	Data     []byte
}

// ErrNoImage reports that the clipboard holds no readable image.
var ErrNoImage = errors.New("no image on the clipboard")
