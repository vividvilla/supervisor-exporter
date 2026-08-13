// supervisord_exporter exposes supervisord process state as Prometheus metrics.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/kolo/xmlrpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var version = "dev" // set via -ldflags

// process mirrors the fields of supervisor.getAllProcessInfo that we export.
// Decoding into a typed struct rather than map[string]interface{} is what keeps
// exitstatus honest: xmlrpc stores <int> into an interface{} as int64, so a
// data["exitstatus"].(int) assertion silently yields 0. Unknown response
// members are ignored by the decoder.
type process struct {
	Name       string `xmlrpc:"name"`
	Group      string `xmlrpc:"group"`
	State      int64  `xmlrpc:"state"`
	StateName  string `xmlrpc:"statename"`
	Start      int64  `xmlrpc:"start"`
	ExitStatus int64  `xmlrpc:"exitstatus"`
}

var procLabels = []string{"name", "group"}

var (
	upDesc = prometheus.NewDesc(
		"supervisord_up",
		"Supervisord XML-RPC connection status (1 if up, 0 if down).",
		nil, nil)
	scrapeDurationDesc = prometheus.NewDesc(
		"supervisord_scrape_duration_seconds",
		"Duration of the last scrape of supervisord.",
		nil, nil)
	infoDesc = prometheus.NewDesc(
		"supervisor_process_info",
		"Constant 1, labelled with the process' human-readable state name.",
		[]string{"name", "group", "state"}, nil)
	procUpDesc = prometheus.NewDesc(
		"supervisor_process_up",
		"1 if the process state is RUNNING, 0 otherwise.",
		procLabels, nil)
	stateDesc = prometheus.NewDesc(
		"supervisor_process_state",
		"Supervisord numeric process state (0=STOPPED 10=STARTING 20=RUNNING 30=BACKOFF 40=STOPPING 100=EXITED 200=FATAL 1000=UNKNOWN).",
		procLabels, nil)
	startTimeDesc = prometheus.NewDesc(
		"supervisor_process_start_time_seconds",
		"Unix timestamp at which the process last started. Uptime is time() - this.",
		procLabels, nil)
	exitStatusDesc = prometheus.NewDesc(
		"supervisor_process_exit_status",
		"Exit status as reported by supervisord. It is 0 both for a clean exit and for a process that has not completed a run (supervisord clears it on spawn), so only read it together with supervisor_process_state.",
		procLabels, nil)
	scrapeErrorsDesc = prometheus.NewDesc(
		"supervisord_scrape_errors_total",
		"Total number of failed scrapes of supervisord.",
		nil, nil)
)

// collector builds every metric fresh per scrape. Const metrics rather than
// package-level GaugeVecs, so concurrent scrapes can't race a Reset() against
// another scrape's Collect().
type collector struct {
	url       string
	transport http.RoundTripper
	errors    atomic.Uint64
}

func (c *collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		upDesc, scrapeDurationDesc, scrapeErrorsDesc, infoDesc, procUpDesc,
		stateDesc, startTimeDesc, exitStatusDesc,
	} {
		ch <- d
	}
}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	started := time.Now()
	procs, err := c.fetch()

	up := 1.0
	if err != nil {
		log.Printf("scrape of %s failed: %v", c.url, err)
		up = 0
		c.errors.Add(1)
	}
	ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, time.Since(started).Seconds())
	ch <- prometheus.MustNewConstMetric(scrapeErrorsDesc, prometheus.CounterValue, float64(c.errors.Load()))
	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, up)
	if err != nil {
		return
	}

	seen := make(map[[2]string]bool, len(procs))
	for _, p := range procs {
		// A duplicate name+group would make promhttp fail the whole scrape.
		key := [2]string{p.Name, p.Group}
		if seen[key] {
			continue
		}
		seen[key] = true

		procUp := 0.0
		if p.StateName == "RUNNING" {
			procUp = 1
		}
		ch <- prometheus.MustNewConstMetric(infoDesc, prometheus.GaugeValue, 1, p.Name, p.Group, p.StateName)
		ch <- prometheus.MustNewConstMetric(procUpDesc, prometheus.GaugeValue, procUp, p.Name, p.Group)
		ch <- prometheus.MustNewConstMetric(stateDesc, prometheus.GaugeValue, float64(p.State), p.Name, p.Group)
		ch <- prometheus.MustNewConstMetric(exitStatusDesc, prometheus.GaugeValue, float64(p.ExitStatus), p.Name, p.Group)

		// A process that has never started reports start=0. Emitting that would
		// make time() - start_time_seconds read as ~57 years of uptime, so leave
		// the series absent instead.
		if p.Start > 0 {
			ch <- prometheus.MustNewConstMetric(startTimeDesc, prometheus.GaugeValue, float64(p.Start), p.Name, p.Group)
		}
	}
}

func (c *collector) fetch() ([]process, error) {
	client, err := xmlrpc.NewClient(c.url, c.transport)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	var procs []process
	if err := client.Call("supervisor.getAllProcessInfo", nil, &procs); err != nil {
		return nil, err
	}
	return procs, nil
}

// rpcTransport bounds the whole XML-RPC exchange and, when configured, adds the
// basic auth that supervisord's [inet_http_server] can require. kolo/xmlrpc
// builds its own http.Client, so neither a client timeout nor a CheckRedirect
// hook is available to us -- both have to live in the RoundTripper.
type rpcTransport struct {
	next     http.RoundTripper
	timeout  time.Duration
	host     string
	username string
	password string
}

func (t *rpcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The deadline has to outlive this call: kolo/xmlrpc reads the body with
	// ReadAll only after RoundTrip returns, so a deadline released here would
	// leave a stalled body read blocked forever. It is released when the body is
	// closed (xmlrpc always closes it) or when it expires, whichever comes first.
	ctx, cancel := context.WithTimeout(req.Context(), t.timeout)
	req = req.Clone(ctx)

	// Credentials are scoped to the configured host. RoundTrippers run once per
	// hop, so setting the header unconditionally would re-attach credentials
	// that net/http deliberately strips from a cross-host redirect.
	if t.username != "" && req.URL.Host == t.host {
		req.SetBasicAuth(t.username, t.password)
	}

	resp, err := t.next.RoundTrip(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func newTransport(rawURL string, timeout time.Duration, username, password string) (http.RoundTripper, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	return &rpcTransport{
		next: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: timeout}).DialContext,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
		},
		timeout:  timeout,
		host:     u.Host,
		username: username,
		password: password,
	}, nil
}

func main() {
	var (
		supervisordURL = flag.String("supervisord-url", "http://localhost:9001/RPC2", "Supervisord XML-RPC URL")
		username       = flag.String("supervisord-username", "", "Username for supervisord basic auth (optional)")
		password       = flag.String("supervisord-password", os.Getenv("SUPERVISORD_PASSWORD"), "Password for supervisord basic auth; prefer the SUPERVISORD_PASSWORD env var")
		timeout        = flag.Duration("supervisord-timeout", 5*time.Second, "Timeout for supervisord XML-RPC calls")
		listenAddress  = flag.String("web.listen-address", ":9876", "Address to listen for HTTP requests")
		metricsPath    = flag.String("web.telemetry-path", "/metrics", "Path under which to expose metrics")
		showVersion    = flag.Bool("version", false, "Display application version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("supervisord_exporter %s\n", version)
		return
	}

	transport, err := newTransport(*supervisordURL, *timeout, *username, *password)
	if err != nil {
		log.Fatalf("invalid -supervisord-url %q: %v", *supervisordURL, err)
	}
	prometheus.MustRegister(&collector{url: *supervisordURL, transport: transport})

	http.Handle(*metricsPath, promhttp.Handler())

	srv := &http.Server{Addr: *listenAddress, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s%s, scraping %s", *listenAddress, *metricsPath, *supervisordURL)
	log.Fatal(srv.ListenAndServe())
}
