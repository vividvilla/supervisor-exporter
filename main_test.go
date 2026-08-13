package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A canned supervisor.getAllProcessInfo reply covering the shapes that matter:
// a RUNNING process, a FATAL one with a non-zero exitstatus, a never-started one
// (start=0), and a duplicate of web that must be suppressed. `logfile` is
// present but absent from the process struct, proving unknown members are
// skipped.
const allProcessInfoReply = `<?xml version="1.0"?>
<methodResponse><params><param><value><array><data>
 <value><struct>
  <member><name>name</name><value><string>web</string></value></member>
  <member><name>group</name><value><string>app</string></value></member>
  <member><name>state</name><value><int>20</int></value></member>
  <member><name>statename</name><value><string>RUNNING</string></value></member>
  <member><name>start</name><value><int>1715774417</int></value></member>
  <member><name>exitstatus</name><value><int>0</int></value></member>
  <member><name>logfile</name><value><string>/var/log/web.out</string></value></member>
 </struct></value>
 <value><struct>
  <member><name>name</name><value><string>worker</string></value></member>
  <member><name>group</name><value><string>app</string></value></member>
  <member><name>state</name><value><int>200</int></value></member>
  <member><name>statename</name><value><string>FATAL</string></value></member>
  <member><name>start</name><value><int>1715783500</int></value></member>
  <member><name>exitstatus</name><value><int>2</int></value></member>
 </struct></value>
 <value><struct>
  <member><name>name</name><value><string>never</string></value></member>
  <member><name>group</name><value><string>app</string></value></member>
  <member><name>state</name><value><int>0</int></value></member>
  <member><name>statename</name><value><string>STOPPED</string></value></member>
  <member><name>start</name><value><int>0</int></value></member>
  <member><name>exitstatus</name><value><int>0</int></value></member>
 </struct></value>
 <value><struct>
  <member><name>name</name><value><string>web</string></value></member>
  <member><name>group</name><value><string>app</string></value></member>
  <member><name>state</name><value><int>20</int></value></member>
  <member><name>statename</name><value><string>RUNNING</string></value></member>
  <member><name>start</name><value><int>1715774999</int></value></member>
  <member><name>exitstatus</name><value><int>0</int></value></member>
 </struct></value>
</data></array></value></param></params></methodResponse>`

func replyServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if _, err := w.Write([]byte(allProcessInfoReply)); err != nil {
			t.Errorf("write reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newCollector(t *testing.T, rawURL, username, password string, timeout time.Duration) *collector {
	t.Helper()
	tr, err := newTransport(rawURL, timeout, username, password)
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	return &collector{url: rawURL, transport: tr}
}

func TestCollect(t *testing.T) {
	srv := replyServer(t)
	c := newCollector(t, srv.URL+"/RPC2", "", "", time.Second)

	// exit_status is the regression guard for decoding: into an interface{} the
	// value arrives as int64, so a .(int) assertion would silently report 0 for
	// worker. start_time is deliberately absent for the never-started process,
	// and web appears once despite being listed twice.
	want := `
# HELP supervisor_process_exit_status Exit status as reported by supervisord. It is 0 both for a clean exit and for a process that has not completed a run (supervisord clears it on spawn), so only read it together with supervisor_process_state.
# TYPE supervisor_process_exit_status gauge
supervisor_process_exit_status{group="app",name="never"} 0
supervisor_process_exit_status{group="app",name="web"} 0
supervisor_process_exit_status{group="app",name="worker"} 2
# HELP supervisor_process_info Constant 1, labelled with the process' human-readable state name.
# TYPE supervisor_process_info gauge
supervisor_process_info{group="app",name="never",state="STOPPED"} 1
supervisor_process_info{group="app",name="web",state="RUNNING"} 1
supervisor_process_info{group="app",name="worker",state="FATAL"} 1
# HELP supervisor_process_start_time_seconds Unix timestamp at which the process last started. Uptime is time() - this.
# TYPE supervisor_process_start_time_seconds gauge
supervisor_process_start_time_seconds{group="app",name="web"} 1.715774417e+09
supervisor_process_start_time_seconds{group="app",name="worker"} 1.7157835e+09
# HELP supervisor_process_state Supervisord numeric process state (0=STOPPED 10=STARTING 20=RUNNING 30=BACKOFF 40=STOPPING 100=EXITED 200=FATAL 1000=UNKNOWN).
# TYPE supervisor_process_state gauge
supervisor_process_state{group="app",name="never"} 0
supervisor_process_state{group="app",name="web"} 20
supervisor_process_state{group="app",name="worker"} 200
# HELP supervisor_process_up 1 if the process state is RUNNING, 0 otherwise.
# TYPE supervisor_process_up gauge
supervisor_process_up{group="app",name="never"} 0
supervisor_process_up{group="app",name="web"} 1
supervisor_process_up{group="app",name="worker"} 0
# HELP supervisord_up Supervisord XML-RPC connection status (1 if up, 0 if down).
# TYPE supervisord_up gauge
supervisord_up 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"supervisord_up",
		"supervisor_process_info",
		"supervisor_process_up",
		"supervisor_process_state",
		"supervisor_process_start_time_seconds",
		"supervisor_process_exit_status",
	); err != nil {
		t.Error(err)
	}
}

func TestCollectSupervisordDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // nothing listening
	c := newCollector(t, srv.URL+"/RPC2", "", "", time.Second)

	// The error counter must reflect this scrape's failure, not lag behind it.
	want := `
# HELP supervisord_scrape_errors_total Total number of failed scrapes of supervisord.
# TYPE supervisord_scrape_errors_total counter
supervisord_scrape_errors_total 1
# HELP supervisord_up Supervisord XML-RPC connection status (1 if up, 0 if down).
# TYPE supervisord_up gauge
supervisord_up 0
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"supervisord_up", "supervisord_scrape_errors_total"); err != nil {
		t.Error(err)
	}
}

func TestCollectBasicAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "admin" || p != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		if _, err := w.Write([]byte(allProcessInfoReply)); err != nil {
			t.Errorf("write reply: %v", err)
		}
	}))
	defer srv.Close()

	c := newCollector(t, srv.URL+"/RPC2", "admin", "s3cret", time.Second)
	if got := testutil.CollectAndCount(c, "supervisor_process_up"); got != 3 {
		t.Errorf("supervisor_process_up series with auth = %d, want 3", got)
	}
}

// Credentials must not follow a redirect to a different host, which is what
// net/http itself does before a RoundTripper gets a chance to re-add them.
func TestCollectAuthNotLeakedAcrossRedirect(t *testing.T) {
	var gotAuth, reached bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		_, _, gotAuth = r.BasicAuth()
		w.Header().Set("Content-Type", "text/xml")
		if _, err := w.Write([]byte(allProcessInfoReply)); err != nil {
			t.Errorf("write reply: %v", err)
		}
	}))
	defer other.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/RPC2", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	c := newCollector(t, srv.URL+"/RPC2", "admin", "s3cret", time.Second)
	testutil.CollectAndCount(c, "supervisord_up")
	if !reached {
		t.Fatal("redirect was never followed, so this test proves nothing about credential leaking")
	}
	if gotAuth {
		t.Error("supervisord credentials were sent to the redirect target host")
	}
}

// kolo/xmlrpc reads the response body only after RoundTrip returns, so a
// header-only timeout would leave this scrape blocked forever and leak a
// goroutine per scrape.
func TestCollectStalledResponseBody(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`<?xml version="1.0"?><methodResponse>`)); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		<-release // stall mid-body, after headers have been sent
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	c := newCollector(t, srv.URL+"/RPC2", "", "", 200*time.Millisecond)

	done := make(chan error, 1)
	go func() {
		done <- testutil.CollectAndCompare(c, strings.NewReader(`
# HELP supervisord_up Supervisord XML-RPC connection status (1 if up, 0 if down).
# TYPE supervisord_up gauge
supervisord_up 0
`), "supervisord_up")
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Collect never returned: the timeout does not bound a stalled response body")
	}
}
