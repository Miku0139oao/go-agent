//go:build darwin

package clipboard

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// ReadImage reads the clipboard through osascript, which writes the clipboard
// «class PNGf» to a temporary file. No extra tooling is required on macOS.
func ReadImage(ctx context.Context) (Image, error) {
	tmp, err := os.CreateTemp("", "go-agent-clipboard-*.png")
	if err != nil {
		return Image{}, err
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(path)

	escaped := strings.ReplaceAll(path, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	script := `set theFile to (POSIX file "` + escaped + `")
set f to open for access theFile with write permission
try
	set eof f to 0
	write (the clipboard as «class PNGf») to f
	close access f
on error errMsg
	try
		close access f
	end try
	error errMsg
end try`
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(out))
		if message == "" {
			message = err.Error()
		}
		return Image{}, fmt.Errorf("osascript: %s", message)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return Image{}, ErrNoImage
	}
	return Image{MIMEType: "image/png", Filename: "clipboard.png", Data: data}, nil
}
