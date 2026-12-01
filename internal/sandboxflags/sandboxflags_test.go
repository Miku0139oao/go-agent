package sandboxflags

import "testing"

func TestBlocked(t *testing.T) {
	cases := []struct {
		arg     string
		want    bool
		matched string
	}{
		// Long flags, plain and with "=" values.
		{"--privileged", true, "privileged"},
		{"--privileged=true", true, "privileged"},
		{"--PRIVILEGED", true, "privileged"},
		{"--cap-add=SYS_ADMIN", true, "cap-add"},
		{"--volume=/:/host", true, "volume"},
		{"--mount=type=bind,source=/,target=/host", true, "mount"},
		{"--device=/dev/kvm", true, "device"},
		{"--security-opt=seccomp=unconfined", true, "security-opt"},
		{"--net=host", true, "net"},
		{"--network=host", true, "net"},
		{"--ipc=host", true, "ipc"},
		{"--uts=host", true, "uts"},
		{"--userns=host", true, "userns"},
		{"--cgroupns=host", true, "cgroupns"},
		{"--pid=host", true, "pid"},
		{"--read-only=false", true, "read-only"},
		{"--memory=8g", true, "memory"},
		{"--memory-swap=-1", true, "memory"},
		{"--cpus=8", true, "cpus"},
		{"--cpuset-cpus=0-7", true, "cpus"},
		{"--pids-limit=99999", true, "pids-limit"},
		{"--user=0", true, "user"},
		{"--ulimit=nofile=1048576", true, "ulimit"},
		{"--volumes-from=other", true, "volume"},

		// Sticky short forms and shorthand clusters.
		{"-v", true, "volume"},
		{"-v/:/host", true, "volume"},
		{"-v/:/host:rw", true, "volume"},
		{"-u", true, "user"},
		{"-u0", true, "user"},
		{"-u root", true, "user"},
		{"-m1g", true, "memory"},
		{"-dv/:/host", true, "volume"},
		{"-itv/:/host", true, "volume"},
		{"-du0", true, "user"},

		// Harmless or value tokens.
		{"", false, ""},
		{"--privileged=false", false, ""},
		{"--cap-drop=ALL", false, ""},
		{"--tmpfs=/volume", false, ""},
		{"--label=volume=x", false, ""},
		{"--env=USER=root", false, ""},
		{"--env", false, ""},
		{"FOO=bar", false, ""},
		{"USER=root", false, ""},
		{"-e", false, ""},
		{"-eUSER=root", false, ""},
		{"-e", false, ""},
		{"-p8080:80", false, ""},
		{"-it", false, ""},
		{"-dit", false, ""},
		{"-w/workspace", false, ""},
		{"alpine", false, ""},
		{"-", false, ""},
	}
	for _, tc := range cases {
		matched, blocked := Blocked(tc.arg)
		if blocked != tc.want || (tc.want && matched != tc.matched) {
			t.Errorf("Blocked(%q) = (%q, %v), want (%q, %v)", tc.arg, matched, blocked, tc.matched, tc.want)
		}
	}
}
