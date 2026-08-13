# supervisord_exporter

Prometheus exporter for [supervisord](http://supervisord.org/), reading process
state over supervisord's XML-RPC interface.

Single file, no config, one binary.

## Install

Grab a static `linux/amd64` or `linux/arm64` binary from the
[releases](../../releases) page (checksums in `SHA256SUMS`):

```shell
curl -sSLO https://github.com/OWNER/supervisord_exporter/releases/latest/download/supervisord_exporter-linux-amd64
sudo install -m 0755 supervisord_exporter-linux-amd64 /usr/local/bin/supervisord_exporter
```

Or build it:

```shell
make build      # -> ./supervisord_exporter
make test
```

## Enable XML-RPC on supervisord

The exporter needs `[inet_http_server]` in `supervisord.conf`:

```ini
[inet_http_server]
port = 127.0.0.1:9001
; optional, see -supervisord-username / SUPERVISORD_PASSWORD below
; username = exporter
; password = changeme
```

Then `supervisorctl reread && supervisorctl update`.

## Run

```shell
./supervisord_exporter
```

Scrapes `http://localhost:9001/RPC2`, serves `/metrics` on `:9876`.

### As a systemd service

```shell
sudo install -m 0644 supervisord_exporter.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now supervisord_exporter
systemctl status supervisord_exporter
journalctl -u supervisord_exporter -f
```

The unit reads flags from an optional `/etc/default/supervisord_exporter`, which
is also where the password belongs if supervisord requires auth — the unit passes
it via the environment so it never appears in `ps`:

```shell
# /etc/default/supervisord_exporter
SUPERVISORD_EXPORTER_OPTS="-supervisord-url http://127.0.0.1:9001/RPC2 -web.listen-address :9876"
SUPERVISORD_PASSWORD=changeme
```

If that file holds a password, restrict it:

```shell
sudo chmod 0600 /etc/default/supervisord_exporter
```

The unit uses `DynamicUser=yes`, so there is no service account to create. It
runs with an empty capability set and a read-only filesystem — the exporter
opens one outbound connection and serves one listener, and needs nothing else.
Replace `DynamicUser=yes` with explicit `User=`/`Group=` lines if your policy
requires a named account.

### As a supervisord program

Self-monitoring has an obvious blind spot — if supervisord dies, so does the
exporter, and `supervisord_up` goes missing rather than to 0. Prefer systemd
unless you already alert on the metric being absent.

```ini
[program:supervisord_exporter]
command = /usr/local/bin/supervisord_exporter
autostart = true
autorestart = true
```

### Flags

| flag | default | |
|---|---|---|
| `-supervisord-url` | `http://localhost:9001/RPC2` | supervisord XML-RPC endpoint |
| `-supervisord-username` | *empty* | basic auth user; auth is skipped when empty |
| `-supervisord-password` | `$SUPERVISORD_PASSWORD` | prefer the env var — a flag value is visible in `ps` |
| `-supervisord-timeout` | `5s` | deadline for the whole XML-RPC exchange (connect, TLS, headers, body) |
| `-web.listen-address` | `:9876` | |
| `-web.telemetry-path` | `/metrics` | |
| `-version` | | print version and exit |

## Metrics

All process metrics are labelled `name` and `group` only, so series count is
bounded by the number of processes.

| metric | |
|---|---|
| `supervisord_up` | 1 if the XML-RPC endpoint answered, 0 otherwise |
| `supervisord_scrape_duration_seconds` | duration of the last scrape |
| `supervisord_scrape_errors_total` | counter of failed scrapes |
| `supervisor_process_up` | 1 if the process is `RUNNING` |
| `supervisor_process_state` | numeric state: `0` STOPPED, `10` STARTING, `20` RUNNING, `30` BACKOFF, `40` STOPPING, `100` EXITED, `200` FATAL, `1000` UNKNOWN |
| `supervisor_process_start_time_seconds` | unix timestamp the process last started; **absent** for a process that has never started |
| `supervisor_process_exit_status` | exit status as reported by supervisord — see the caveat below |
| `supervisor_process_info` | constant `1`, additionally labelled `state` with the state name, for dashboard joins |

Two things to know before you alert on these:

- **`exit_status` is only meaningful next to `state`.** supervisord reports `0`
  while a process is running and clears it on every spawn, so a process that
  died with code 2 and was restarted reports `0`. Read it joined to
  `supervisor_process_state` (`100` EXITED, `200` FATAL), never alone.
- **When supervisord is unreachable**, `supervisord_up` is 0 and no
  `supervisor_process_*` series are emitted at all — so an alert must not read a
  missing process as a healthy one. `SupervisordDown` in `alert_rules.yml`
  covers that.

Sample:

```
supervisord_up 1
supervisor_process_up{group="app",name="web"} 1
supervisor_process_state{group="app",name="web"} 20
supervisor_process_start_time_seconds{group="app",name="web"} 1.715774417e+09
supervisor_process_exit_status{group="app",name="web"} 0
supervisor_process_info{group="app",name="web",state="RUNNING"} 1
```

### Useful queries

```promql
# uptime in seconds, computed by Prometheus so exporter clock skew can't lie
# (never-started processes are absent here rather than reporting ~57 years)
time() - supervisor_process_start_time_seconds

# anything not running
supervisor_process_up == 0

# processes supervisord gave up on
supervisor_process_state == 200

# restarts in the last 15m
changes(supervisor_process_start_time_seconds[15m])
```

`alert_rules.yml` ships rules for not-running, FATAL, flapping, and
supervisord-unreachable.

## Notes

Uptime is deliberately exposed as a start timestamp rather than a
`supervisor_process_uptime` gauge: Prometheus computes the difference at query
time, which stays correct when the exporter's clock differs from supervisord's.

## License

MIT
