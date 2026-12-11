package cli

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/llm"
	"github.com/Miku0139oao/go-agent/internal/skills"
	"github.com/Miku0139oao/go-agent/internal/store"
)

// maxLocalImageBytes caps each --image attachment at 5 MiB.
const maxLocalImageBytes = 5 * 1024 * 1024

// newSkillsLoader builds a skills loader from the effective configuration.
func newSkillsLoader(cfg *config.Config, paths config.Paths) *skills.Loader {
	if cfg == nil {
		cfg = config.DefaultConfig()
	}
	// Built-in skills ship inside the binary; seed any missing ones into the
	// home's skills directory so every install (CLI, gateway, mcp profiles)
	// has them without a separate install step. Completed directories are
	// never overwritten, so user edits survive. A seed failure is not fatal —
	// the loader still serves whatever is on disk — but it must be visible,
	// because a half-seeded directory would otherwise fail silently.
	if err := skills.SeedBuiltins(paths.SkillsDir); err != nil {
		log.Printf("go-agent: seed built-in skills: %v", err)
	}
	return skills.NewLoader(paths.SkillsDir, cfg.Skills.ExtraDirs, cfg.Skills.Disabled)
}

// openStoreOnly opens state.db for commands that need nothing else. It ensures
// the home layout exists first.
func openStoreOnly(cmd *cobra.Command) (*store.Store, config.Paths, error) {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return nil, config.Paths{}, err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return nil, paths, err
	}
	st, err := store.Open(paths.StateDB)
	if err != nil {
		return nil, paths, err
	}
	return st, paths, nil
}

// loadConfigForHome loads config.yaml plus .env for read-only commands.
func loadConfigForHome(cmd *cobra.Command) (*config.Config, config.Paths, error) {
	home, err := effectiveHomeFromCmd(cmd)
	if err != nil {
		return nil, config.Paths{}, err
	}
	paths := config.NewPaths(home)
	if err := paths.EnsureDirs(); err != nil {
		return nil, paths, err
	}
	cfg, paths, err := config.Load(paths.Home)
	return cfg, paths, err
}

// loadLocalImages reads the --image files into llm.ImagePart values. Formats are
// sniffed from content (with an extension fallback) and each file is capped at
// 5 MiB. Supported formats are PNG, JPEG, WebP and GIF.
func loadLocalImages(paths []string) ([]llm.ImagePart, error) {
	images := make([]llm.ImagePart, 0, len(paths))
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", path, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("image %s: is a directory", path)
		}
		if info.Size() > maxLocalImageBytes {
			return nil, fmt.Errorf("image %s: %d bytes exceeds the %d MiB limit", path, info.Size(), maxLocalImageBytes/(1024*1024))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", path, err)
		}
		mimeType := detectImageMIME(path, data)
		if mimeType == "" {
			return nil, fmt.Errorf("image %s: unsupported format (want PNG, JPEG, WebP or GIF)", path)
		}
		images = append(images, llm.ImagePart{
			MIMEType: mimeType,
			Data:     data,
			Filename: filepath.Base(path),
		})
	}
	return images, nil
}

// detectImageMIME sniffs data with http.DetectContentType and falls back to the
// file extension. It returns "" when the file is not a supported image.
func detectImageMIME(name string, data []byte) string {
	if len(data) > 0 {
		if mime := normalizeImageMIME(http.DetectContentType(data)); mime != "" {
			return mime
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return ""
}

// normalizeImageMIME returns a supported image MIME type or "".
func normalizeImageMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return mime
	}
	return ""
}

// clip shortens s to at most n runes for table output.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	if n == 1 {
		return "…"
	}
	return string(runes[:n-1]) + "…"
}

// dash replaces an empty value with an em dash for table output.
func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}
