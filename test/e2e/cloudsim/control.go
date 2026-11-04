package cloudsim

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Handler is the control API. A target is an account's name, a kind (s3,
// drive, onedrive, disk) for all of that kind, or "all".
//
//	GET    /healthz
//	GET    /accounts                         every account, with state and counters
//	GET    /accounts/{target}                one account, or a list for a kind or all
//	PATCH  /accounts/{target}/conditions     change the conditions given
//	PUT    /accounts/{target}/conditions     replace them
//	DELETE /accounts/{target}/conditions     back to the topology's
//	PUT    /accounts/{target}/outage         {"for": "30s", "mode": "refuse|hang|error"} or {"until": ...}
//	DELETE /accounts/{target}/outage
//	PUT    /accounts/{target}/revoked        refuse the credentials: an S3 key made inactive,
//	                                         a Drive or OneDrive account's access removed for good
//	DELETE /accounts/{target}/revoked        an S3 key active again; a Drive or OneDrive account
//	                                         signs in again instead
//	POST   /accounts/{target}/lapse          {"before": time}: OneDrive refresh tokens issued before then
//	                                         lapse, as Microsoft's do 90 days on; no body for now
//	POST   /accounts/{name}/keys             a new S3 access key, the old one deleted
//	POST   /accounts/{target}/damage/{fault} delete|corrupt|truncate|stale|wipe, a Selection as the body
//	DELETE /counters                         zero every account's counters
//	GET    /google                           the OAuth client and Google's URLs
//	GET    /microsoft                        the Microsoft app, its secret, and Microsoft's URLs
//	POST   /microsoft/secret                 the app's secret expires; the app gets a new one
//	GET    /metrics                          Prometheus metrics
func (s *Sim) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, map[string]bool{"ok": true}) })
	mux.HandleFunc("GET /accounts", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, reports(s.accounts)) })
	mux.HandleFunc("GET /accounts/{target}", func(w http.ResponseWriter, r *http.Request) {
		if a, ok := s.account(r.PathValue("target")); ok {
			reply(w, http.StatusOK, a.report())
			return
		}
		s.each(w, r, func(*account) error { return nil })
	})
	mux.HandleFunc("PATCH /accounts/{target}/conditions", s.conditions(true))
	mux.HandleFunc("PUT /accounts/{target}/conditions", s.conditions(false))
	mux.HandleFunc("DELETE /accounts/{target}/conditions", func(w http.ResponseWriter, r *http.Request) {
		s.each(w, r, func(a *account) error { return a.setConditions(a.Account.Conditions) })
	})
	mux.HandleFunc("PUT /accounts/{target}/outage", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			For   Duration  `json:"for"`
			Until time.Time `json:"until"`
			Mode  string    `json:"mode"`
		}
		if !decode(w, r, &in) {
			return
		}
		o := Outage{Until: in.Until, Mode: in.Mode}
		if in.For > 0 {
			o.Until = time.Now().Add(time.Duration(in.For))
		}
		if o.Mode == "" {
			o.Mode = OutageRefuse
		}
		if o.Mode != OutageRefuse && o.Mode != OutageHang && o.Mode != OutageError {
			reply(w, http.StatusBadRequest, errorBody("outage mode %q: refuse, hang or error", o.Mode))
			return
		}
		if !o.Until.After(time.Now()) {
			reply(w, http.StatusBadRequest, errorBody("an outage needs a length (for) or an end (until) to come"))
			return
		}
		s.each(w, r, func(a *account) error {
			a.mu.Lock()
			a.outage = &o
			a.mu.Unlock()
			return nil
		})
	})
	mux.HandleFunc("DELETE /accounts/{target}/outage", func(w http.ResponseWriter, r *http.Request) {
		s.each(w, r, func(a *account) error {
			a.mu.Lock()
			a.outage = nil
			a.mu.Unlock()
			return nil
		})
	})
	revoke := func(v bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.each(w, r, func(a *account) error {
				switch {
				case a.Kind == KindDisk:
					// TritonDrive reaches disks directly.
				case a.Kind == KindDrive && v:
					s.google.revoke(a)
				case a.Kind == KindDrive:
					// A revoked grant stays revoked, as Google's do: the
					// account's user signs in again for a new one.
				case a.Kind == KindOneDrive && v:
					s.microsoft.revoke(a)
				case a.Kind == KindOneDrive:
					// As Drive's: the account signs in again.
				default:
					a.mu.Lock()
					a.revoked = v
					a.mu.Unlock()
				}
				return nil
			})
		}
	}
	mux.HandleFunc("PUT /accounts/{target}/revoked", revoke(true))
	mux.HandleFunc("DELETE /accounts/{target}/revoked", revoke(false))
	mux.HandleFunc("POST /accounts/{target}/lapse", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Before time.Time `json:"before"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.Before.IsZero() {
			in.Before = time.Now()
		}
		s.each(w, r, func(a *account) error {
			if a.Kind != KindOneDrive {
				return fmt.Errorf("only OneDrive refresh tokens lapse")
			}
			s.microsoft.lapse(a, in.Before)
			return nil
		})
	})
	mux.HandleFunc("POST /accounts/{name}/keys", func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.account(r.PathValue("name"))
		if !ok {
			reply(w, http.StatusNotFound, errorBody("no account %q", r.PathValue("name")))
			return
		}
		if a.Kind != KindS3 {
			reply(w, http.StatusBadRequest, errorBody("%s is not an S3 account: only S3 accounts have access keys", a.Name))
			return
		}
		s.newKey(a)
		reply(w, http.StatusOK, a.report())
	})
	mux.HandleFunc("POST /accounts/{target}/damage/{fault}", func(w http.ResponseWriter, r *http.Request) {
		var sel Selection
		if !decode(w, r, &sel) {
			return
		}
		list, err := s.targets(r.PathValue("target"))
		if err != nil {
			reply(w, http.StatusNotFound, errorBody("%v", err))
			return
		}
		out := []Damage{}
		for _, a := range list {
			d, err := damage(a.store, r.PathValue("fault"), sel)
			d.Account = a.Name
			if err != nil {
				reply(w, http.StatusBadRequest, errorBody("%s: %v", a.Name, err))
				return
			}
			out = append(out, d)
		}
		reply(w, http.StatusOK, out)
	})
	mux.HandleFunc("DELETE /counters", func(w http.ResponseWriter, r *http.Request) {
		for _, a := range s.accounts {
			a.requests.Store(0)
			a.bytesIn.Store(0)
			a.bytesOut.Store(0)
			a.mu.Lock()
			a.faults = map[string]int64{}
			a.mu.Unlock()
		}
		reply(w, http.StatusOK, reports(s.accounts))
	})
	mux.HandleFunc("GET /google", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, s.Google()) })
	mux.HandleFunc("GET /microsoft", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, s.Microsoft()) })
	mux.HandleFunc("POST /microsoft/secret", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, s.newSecret()) })
	mux.HandleFunc("GET /metrics", s.metrics)
	return mux
}

// targets resolves a target to its accounts.
func (s *Sim) targets(t string) ([]*account, error) {
	if a, ok := s.account(t); ok {
		return []*account{a}, nil
	}
	var out []*account
	for _, a := range s.accounts {
		if t == "all" || a.Kind == t {
			out = append(out, a)
		}
	}
	if len(out) == 0 && t != KindS3 && t != KindDrive && t != KindOneDrive && t != KindDisk {
		return nil, fmt.Errorf("no account %q", t)
	}
	return out, nil
}

// each applies fn to the target's accounts and replies with them.
func (s *Sim) each(w http.ResponseWriter, r *http.Request, fn func(*account) error) {
	list, err := s.targets(r.PathValue("target"))
	if err != nil {
		reply(w, http.StatusNotFound, errorBody("%v", err))
		return
	}
	for _, a := range list {
		if err := fn(a); err != nil {
			reply(w, http.StatusBadRequest, errorBody("%s: %v", a.Name, err))
			return
		}
	}
	reply(w, http.StatusOK, reports(list))
}

// conditions sets the target's conditions from the body: merged into each
// account's own, or replacing them.
func (s *Sim) conditions(merge bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			reply(w, http.StatusBadRequest, errorBody("%v", err))
			return
		}
		if _, err := s.targets(r.PathValue("target")); err != nil {
			reply(w, http.StatusNotFound, errorBody("%v", err))
			return
		}
		var c Conditions
		if err := strictJSON(body, &c); err != nil {
			reply(w, http.StatusBadRequest, errorBody("conditions: %v", err))
			return
		}
		if err := c.Validate(); err != nil && !merge {
			reply(w, http.StatusBadRequest, errorBody("conditions: %v", err))
			return
		}
		s.each(w, r, func(a *account) error {
			next := c
			if merge {
				next, _, _ = a.state()
				if err := strictJSON(body, &next); err != nil {
					return err
				}
			}
			return a.setConditions(next)
		})
	}
}

func strictJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err == nil {
		err = strictJSON(b, v)
	}
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody("%v", err))
		return false
	}
	return true
}

func reports(list []*account) []Account {
	out := make([]Account, 0, len(list))
	for _, a := range list {
		out = append(out, a.report())
	}
	return out
}

func errorBody(format string, args ...any) map[string]string {
	return map[string]string{"error": fmt.Sprintf(format, args...)}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// metrics serves the accounts' counters, state and conditions in
// Prometheus's text format.
func (s *Sim) metrics(w http.ResponseWriter, r *http.Request) {
	list := reports(s.accounts)
	var b strings.Builder
	family := func(name, typ, help string, value func(Account) (float64, bool)) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		for _, a := range list {
			if v, ok := value(a); ok {
				fmt.Fprintf(&b, "%s{account=%q,kind=%q} %v\n", name, a.Name, a.Kind, v)
			}
		}
	}
	served := func(a Account) bool { return a.Kind != KindDisk }
	family("cloudsim_requests_total", "counter", "Requests the account received.", func(a Account) (float64, bool) { return float64(a.Counters.Requests), served(a) })
	family("cloudsim_delete_requests_total", "counter", "Requests the account received that delete.", func(a Account) (float64, bool) { return float64(a.Counters.Deletes), served(a) })
	family("cloudsim_received_bytes_total", "counter", "Bytes uploaded to the account.", func(a Account) (float64, bool) { return float64(a.Counters.BytesIn), served(a) })
	family("cloudsim_sent_bytes_total", "counter", "Bytes downloaded from the account.", func(a Account) (float64, bool) { return float64(a.Counters.BytesOut), served(a) })
	family("cloudsim_stored_bytes", "gauge", "Bytes the account stores.", func(a Account) (float64, bool) { return float64(a.Stored), true })
	family("cloudsim_objects", "gauge", "Objects the account stores.", func(a Account) (float64, bool) { return float64(a.Objects), true })
	family("cloudsim_recycle_bin_bytes", "gauge", "Bytes a OneDrive account's recycle bin holds.", func(a Account) (float64, bool) {
		return float64(a.Bin), a.Kind == KindOneDrive
	})
	family("cloudsim_up", "gauge", "1 unless the account is in an outage or its credentials are revoked.", func(a Account) (float64, bool) {
		if a.Outage != nil || a.Revoked {
			return 0, true
		}
		return 1, true
	})
	family("cloudsim_latency_seconds", "gauge", "The account's configured latency.", func(a Account) (float64, bool) {
		return time.Duration(a.Conditions.Latency).Seconds(), served(a)
	})
	family("cloudsim_quota_bytes", "gauge", "The account's storage quota; absent for none.", func(a Account) (float64, bool) {
		return float64(a.Conditions.Quota), a.Conditions.Quota > 0
	})
	b.WriteString("# HELP cloudsim_faults_total Faults the account injected, by kind.\n# TYPE cloudsim_faults_total counter\n")
	for _, a := range list {
		kinds := make([]string, 0, len(a.Counters.Faults))
		for k := range a.Counters.Faults {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, k := range kinds {
			fmt.Fprintf(&b, "cloudsim_faults_total{account=%q,kind=%q,fault=%q} %d\n", a.Name, a.Kind, k, a.Counters.Faults[k])
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	io.WriteString(w, b.String())
}
