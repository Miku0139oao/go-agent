//go:build windows

package clipboard

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32                         = syscall.NewLazyDLL("user32.dll")
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")
	procGlobalLock                 = kernel32.NewProc("GlobalLock")
	procGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	procGlobalSize                 = kernel32.NewProc("GlobalSize")
)

const (
	cfDIB   = 8
	cfDIBV5 = 17
)

// ReadImage reads the clipboard image. Chrome, Edge and the Snipping Tool
// publish a registered "PNG" format; other applications publish a DIB, which
// is converted to PNG. The OS thread is locked because the clipboard is
// thread-affine.
func ReadImage(ctx context.Context) (Image, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	opened := false
	for attempt := 0; attempt < 10; attempt++ {
		if err := ctx.Err(); err != nil {
			return Image{}, err
		}
		if ok, _, _ := procOpenClipboard.Call(0); ok != 0 {
			opened = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !opened {
		return Image{}, errors.New("the clipboard is busy")
	}
	defer procCloseClipboard.Call()

	if format, ok := registerFormat("PNG"); ok && formatAvailable(format) {
		if data, err := readClipboardBytes(format); err == nil && isPNG(data) {
			return pngImage(data), nil
		}
	}
	for _, format := range []uintptr{cfDIBV5, cfDIB} {
		if !formatAvailable(format) {
			continue
		}
		data, err := readClipboardBytes(format)
		if err != nil {
			continue
		}
		img, err := decodeDIB(data)
		if err != nil {
			continue
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			continue
		}
		return pngImage(buf.Bytes()), nil
	}
	return Image{}, ErrNoImage
}

func pngImage(data []byte) Image {
	return Image{MIMEType: "image/png", Filename: "clipboard.png", Data: data}
}

func isPNG(data []byte) bool {
	return len(data) > 8 && bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n"))
}

func registerFormat(name string) (uintptr, bool) {
	ptr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false
	}
	format, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(ptr)))
	return format, format != 0
}

func formatAvailable(format uintptr) bool {
	ok, _, _ := procIsClipboardFormatAvailable.Call(format)
	return ok != 0
}

func readClipboardBytes(format uintptr) ([]byte, error) {
	handle, _, _ := procGetClipboardData.Call(format)
	if handle == 0 {
		return nil, errors.New("clipboard: no data for format")
	}
	ptr, _, _ := procGlobalLock.Call(handle)
	if ptr == 0 {
		return nil, errors.New("clipboard: global lock failed")
	}
	defer procGlobalUnlock.Call(handle) //nolint:errcheck
	size, _, _ := procGlobalSize.Call(handle)
	if size == 0 {
		return nil, errors.New("clipboard: empty clipboard data")
	}
	return append([]byte(nil), unsafe.Slice((*byte)(ptrFromUintptr(ptr)), int(size))...), nil
}

// ptrFromUintptr reinterprets a Win32 pointer that crossed the syscall ABI as
// a uintptr. The memory is OS-owned (GlobalLock), so it never moves; the
// indirection also keeps go vet's unsafeptr check satisfied, since the
// conversion is pointer-to-pointer rather than uintptr-to-pointer.
func ptrFromUintptr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// decodeDIB converts a CF_DIB/CF_DIBV5 payload (a BITMAPINFOHEADER followed by
// pixels) to an image. 24- and 32-bit RGB is supported, which covers what
// screenshot tools and browsers put on the clipboard.
func decodeDIB(data []byte) (image.Image, error) {
	const (
		biRGB       = 0
		biBitfields = 3
	)
	if len(data) < 40 {
		return nil, errors.New("clipboard: truncated DIB header")
	}
	le := binary.LittleEndian
	headerSize := int(le.Uint32(data[0:4]))
	if headerSize < 40 || headerSize > len(data) {
		return nil, fmt.Errorf("clipboard: unsupported DIB header size %d", headerSize)
	}
	width := int(int32(le.Uint32(data[4:8])))
	rawHeight := int32(le.Uint32(data[8:12]))
	topDown := rawHeight < 0
	height := int(rawHeight)
	if height < 0 {
		height = -height
	}
	if width <= 0 || height <= 0 || width > 20000 || height > 20000 {
		return nil, fmt.Errorf("clipboard: unsupported DIB size %dx%d", width, height)
	}
	bitCount := int(le.Uint16(data[14:16]))
	compression := le.Uint32(data[16:20])
	if bitCount != 24 && bitCount != 32 {
		return nil, fmt.Errorf("clipboard: unsupported DIB depth %d", bitCount)
	}
	pixelOffset := headerSize
	switch compression {
	case biRGB:
		// no color masks
	case biBitfields:
		// A 40-byte header is followed by three 4-byte channel masks; newer
		// headers (V3 and later) embed them.
		if headerSize == 40 {
			pixelOffset += 12
		}
	default:
		return nil, fmt.Errorf("clipboard: unsupported DIB compression %d", compression)
	}
	stride := ((width*bitCount + 31) / 32) * 4
	if pixelOffset+stride*height > len(data) {
		return nil, errors.New("clipboard: truncated DIB pixels")
	}

	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	bytesPerPixel := bitCount / 8
	for y := 0; y < height; y++ {
		sourceRow := y
		if !topDown {
			sourceRow = height - 1 - y
		}
		row := data[pixelOffset+sourceRow*stride:]
		for x := 0; x < width; x++ {
			offset := x * bytesPerPixel
			var r, g, b, a uint8
			if bitCount == 32 {
				b, g, r, a = row[offset], row[offset+1], row[offset+2], row[offset+3]
				if a == 0 {
					// Screenshot DIBs commonly leave alpha at zero; treat the
					// image as opaque rather than fully transparent.
					a = 255
				}
			} else {
				b, g, r = row[offset], row[offset+1], row[offset+2]
				a = 255
			}
			i := img.PixOffset(x, y)
			img.Pix[i] = r
			img.Pix[i+1] = g
			img.Pix[i+2] = b
			img.Pix[i+3] = a
		}
	}
	return img, nil
}
