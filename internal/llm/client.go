package llm

import (
	"net/http"
	"time"
)

// defaultHTTPClient is used when a provider config does not supply a client.
// ResponseHeaderTimeout bounds how long a request may wait for response
// headers, so a server that accepts the connection but never answers cannot
// hang a call. An established stream body is bounded by the idle watchdog
// instead of an overall client timeout: a legitimate stream can last minutes.
var defaultHTTPClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: transport}
}()
