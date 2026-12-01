//go:build !windows && !darwin && !linux

package clipboard

import "context"

// ReadImage is unsupported on this platform.
func ReadImage(context.Context) (Image, error) {
	return Image{}, ErrNoImage
}
