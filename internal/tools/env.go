package tools

import "os"

// EnvResolver supplies one runtime's environment to tools that read
// credentials or spawn child processes. Get resolves a variable (the real
// process environment first, then the runtime home's .env); ChildEnv builds a
// subprocess environment from a process snapshot plus the runtime-only values.
// config.EnvResolver implements it. A nil resolver means the bare process
// environment.
type EnvResolver interface {
	Get(key string) string
	ChildEnv(base []string) []string
}

// envGet resolves key through env, falling back to the process environment.
func envGet(env EnvResolver, key string) string {
	if env != nil {
		return env.Get(key)
	}
	return os.Getenv(key)
}

// envChild builds a child process environment for env, or nil when no
// resolver is configured (exec then inherits the process environment).
func envChild(env EnvResolver) []string {
	if env == nil {
		return nil
	}
	return env.ChildEnv(os.Environ())
}
