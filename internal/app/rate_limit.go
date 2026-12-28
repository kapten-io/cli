package app

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// rateLimitRetries is how often a refused write is sent again, as Restish
	// does for reads.
	rateLimitRetries = 2
	// maxRateLimitWait bounds one wait. The API counts requests per minute.
	maxRateLimitWait = time.Minute
)

// tlsOptions change the TLS settings of Go's own transport, which Restish
// refuses to do on another one.
var tlsOptions = []string{
	"--rsh-insecure", "--rsh-client-cert", "--rsh-client-key", "--rsh-tls-signer", "--rsh-ca-cert", "--rsh-tls-min-version",
}

// WaitOutRateLimit makes the writes of the process's command wait out the
// API's rate limit. Restish takes no transport from an embedder and uses
// http.DefaultTransport, so main calls it once, before the command runs.
// Commands with TLS options keep Go's transport, and the MCP server, whose
// calls have a deadline, leaves the retry to the agent.
func WaitOutRateLimit(args []string, log io.Writer) {
	if words := commandWords(args); os.Getenv("RSH_INSECURE") != "" || (len(words) > 0 && words[0] == "mcp") {
		return
	}
	for _, option := range tlsOptions {
		if optionSet(args, option) {
			return
		}
	}
	http.DefaultTransport = rateLimitTransport{inner: http.DefaultTransport, log: log}
}

// rateLimitTransport sends a write the API refused with a 429 again, after
// the wait the API asks for. Restish does it for reads only: its switch for
// writes, --rsh-retry-unsafe, also repeats one that may have run (a server
// error, a lost connection). A request refused with a 429 did not run.
type rateLimitTransport struct {
	inner http.RoundTripper
	log   io.Writer
	// reads makes reads wait too, for the requests that Restish does not send.
	reads bool
}

func (t rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only the API takes a Bearer token: a login has its own retries.
	retried := (t.reads || req.Method != http.MethodGet && req.Method != http.MethodHead) &&
		strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ")
	hasBody := req.Body != nil && req.Body != http.NoBody
	for attempt := 0; ; attempt++ {
		resp, err := t.inner.RoundTrip(req)
		if err != nil || !retried || resp.StatusCode != http.StatusTooManyRequests || attempt == rateLimitRetries {
			return resp, err
		}
		seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		wait := time.Duration(seconds) * time.Second
		if err != nil || wait <= 0 || wait > maxRateLimitWait || (hasBody && req.GetBody == nil) {
			return resp, nil
		}
		_ = resp.Body.Close()
		fmt.Fprintf(t.log, "kapten: too many requests, trying again in %s\n", wait)
		if err := sleepContext(req.Context(), wait); err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		if hasBody {
			if req.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
		}
	}
}
