//go:build windows

package clipboard

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

// dib24 builds a bottom-up 24-bit DIB whose top-left pixel is red and whose
// bottom-right pixel is blue.
func dib24(width, height int) []byte {
	stride := ((width*24 + 31) / 32) * 4
	data := make([]byte, 40+stride*height)
	le := littleEndian{}
	le.putUint32(data[0:], 40)             // biSize
	le.putUint32(data[4:], uint32(width))  // biWidth
	le.putUint32(data[8:], uint32(height)) // biHeight (bottom-up)
	le.putUint16(data[12:], 1)             // biPlanes
	le.putUint16(data[14:], 24)            // biBitCount
	le.putUint32(data[16:], 0)             // BI_RGB
	// Row 0 of the pixel array is the BOTTOM row. Paint the first (bottom)
	// row blue and the last (top) row red at their first pixels.
	rows := height
	bottom := data[40 : 40+stride]
	bottom[0], bottom[1], bottom[2] = 255, 0, 0 // BGR blue
	top := data[40+(rows-1)*stride:]
	top[0], top[1], top[2] = 0, 0, 255 // BGR red
	return data
}

type littleEndian struct{}

func (littleEndian) putUint16(b []byte, v uint16) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
}

func (littleEndian) putUint32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func TestDecodeDIB24BottomUp(t *testing.T) {
	img, err := decodeDIB(dib24(4, 3))
	if err != nil {
		t.Fatalf("decodeDIB: %v", err)
	}
	if img.Bounds().Dx() != 4 || img.Bounds().Dy() != 3 {
		t.Fatalf("bounds = %v", img.Bounds())
	}
	r, g, b, a := img.At(0, 0).RGBA()
	if r>>8 != 255 || g>>8 != 0 || b>>8 != 0 || a>>8 != 255 {
		t.Fatalf("top-left = %d,%d,%d,%d, want red", r>>8, g>>8, b>>8, a>>8)
	}
	r, g, b, _ = img.At(0, 2).RGBA()
	if b>>8 != 255 || r>>8 != 0 || g>>8 != 0 {
		t.Fatalf("bottom-left = %d,%d,%d, want blue", r>>8, g>>8, b>>8)
	}
}

func TestDecodeDIB32TopDownOpaqueFallback(t *testing.T) {
	width, height := 2, 2
	stride := width * 4
	data := make([]byte, 40+stride*height)
	le := littleEndian{}
	le.putUint32(data[0:], 40)
	le.putUint32(data[4:], uint32(width))
	le.putUint32(data[8:], uint32(int32(-height))) // top-down
	le.putUint16(data[12:], 1)
	le.putUint16(data[14:], 32)
	// top-left green, alpha left at zero to exercise the opaque fallback
	data[40+0], data[40+1], data[40+2], data[40+3] = 0, 255, 0, 0

	img, err := decodeDIB(data)
	if err != nil {
		t.Fatalf("decodeDIB: %v", err)
	}
	r, g, b, a := img.At(0, 0).RGBA()
	if g>>8 != 255 || r>>8 != 0 || b>>8 != 0 || a>>8 != 255 {
		t.Fatalf("top-left = %d,%d,%d,%d, want opaque green", r>>8, g>>8, b>>8, a>>8)
	}
}

func TestDecodeDIBRejectsTruncated(t *testing.T) {
	if _, err := decodeDIB(make([]byte, 10)); err == nil {
		t.Fatal("truncated DIB accepted")
	}
	full := dib24(4, 3)
	if _, err := decodeDIB(full[:len(full)-4]); err == nil {
		t.Fatal("truncated pixel data accepted")
	}
}

// TestPNGRoundTrip ensures the converted image encodes to a decodable PNG.
func TestPNGRoundTrip(t *testing.T) {
	img, err := decodeDIB(dib24(2, 2))
	if err != nil {
		t.Fatalf("decodeDIB: %v", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if !isPNG(buf.Bytes()) {
		t.Fatal("encoded image is not a PNG")
	}
	decoded, err := png.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if decoded.Bounds() != image.Rect(0, 0, 2, 2) {
		t.Fatalf("decoded bounds = %v", decoded.Bounds())
	}
}
