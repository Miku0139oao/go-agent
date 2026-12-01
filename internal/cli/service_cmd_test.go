package cli

import (
	"strings"
	"testing"

	"github.com/Miku0139oao/go-agent/internal/service"
)

func TestFormatServiceStatus(t *testing.T) {
	running := formatServiceStatus(service.Status{
		Platform:  "linux",
		Installed: true,
		Running:   true,
		Path:      "/home/ada/.config/systemd/user/go-agent.service",
		Detail:    "systemd: is-active=active, is-enabled=enabled",
	})
	for _, want := range []string{
		"service: installed, running",
		"platform:   linux",
		"definition: /home/ada/.config/systemd/user/go-agent.service",
		"is-active=active",
	} {
		if !strings.Contains(running, want) {
			t.Fatalf("status output missing %q:\n%s", want, running)
		}
	}

	stopped := formatServiceStatus(service.Status{Platform: "darwin", Installed: true, Path: "/tmp/x.plist"})
	if !strings.Contains(stopped, "service: installed, not running") {
		t.Fatalf("stopped output = %q", stopped)
	}

	missing := formatServiceStatus(service.Status{Platform: "windows"})
	if !strings.Contains(missing, "service: not installed") || strings.Contains(missing, "definition:") {
		t.Fatalf("missing output = %q", missing)
	}
}

func TestServiceCommandRegistered(t *testing.T) {
	root := NewRootCmd()
	for _, name := range []string{"install", "uninstall", "status"} {
		cmd, _, err := root.Find([]string{"service", name})
		if err != nil {
			t.Fatalf("find service %s: %v", name, err)
		}
		if cmd.Name() != name {
			t.Fatalf("service %s resolved to %q", name, cmd.Name())
		}
	}
}
