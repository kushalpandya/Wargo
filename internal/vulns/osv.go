// SPDX-License-Identifier: AGPL-3.0-only

package vulns

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OSV asks api.osv.dev. Only package names, versions and the
// distribution are sent; advisories are cached for a day.
type OSV struct {
	HTTP *http.Client
	// Base is the API root (tests replace it).
	Base string

	mu    sync.Mutex
	cache map[string]advisory
}

// advisory is the part of an OSV record a scan uses, kept small for the
// cache (records carry long descriptions and package lists).
type advisory struct {
	severity Severity
	title    string
	fixed    []fixedIn
	at       time.Time
}

type fixedIn struct{ pkg, ecosystem, version string }

// fixedFor is the version fixing pkg in ecosystem. OSV names Ubuntu's LTS
// records "Ubuntu:22.04:LTS", so that suffix also matches; Ubuntu Pro
// records ("Ubuntu:Pro:22.04:LTS") don't.
func (a advisory) fixedFor(pkg, ecosystem string) string {
	for _, f := range a.fixed {
		if f.pkg == pkg && (strings.EqualFold(f.ecosystem, ecosystem) || strings.EqualFold(f.ecosystem, ecosystem+":LTS")) {
			return f.version
		}
	}
	return ""
}

const (
	osvBatch     = 1000 // queries per querybatch request (the API's limit)
	osvCacheFor  = 24 * time.Hour
	osvMaxDetail = 2 << 20
	osvWorkers   = 4
)

// osvVuln is the part of an OSV record Wargo reads.
type osvVuln struct {
	ID       string `json:"id"`
	Summary  string `json:"summary"`
	Details  string `json:"details"`
	Severity []struct {
		Type  string `json:"type"`
		Score string `json:"score"`
	} `json:"severity"`
	Affected []struct {
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
		Ranges []struct {
			Events []map[string]string `json:"events"`
		} `json:"ranges"`
		Severity []struct {
			Type  string `json:"type"`
			Score string `json:"score"`
		} `json:"severity"`
	} `json:"affected"`
}

// severity is the worst of the record's CVSS v3 scores, else the
// distribution's own rating (Ubuntu's priority).
func (v osvVuln) severity() Severity {
	best := Unknown
	consider := func(typ, score string) {
		var s Severity
		switch typ {
		case "CVSS_V3":
			if n, ok := CVSS3Score(score); ok {
				s = SeverityOf(n)
			}
		case "Ubuntu":
			s = ParseSeverity(score)
		}
		if s != "" && s.Rank() < best.Rank() {
			best = s
		}
	}
	for _, s := range v.Severity {
		consider(s.Type, s.Score)
	}
	for _, a := range v.Affected {
		for _, s := range a.Severity {
			consider(s.Type, s.Score)
		}
	}
	return best
}

// advisory keeps the first fixed version per affected package.
func (v osvVuln) advisory() advisory {
	a := advisory{severity: v.severity(), title: v.title()}
	for _, af := range v.Affected {
	ranges:
		for _, r := range af.Ranges {
			for _, e := range r.Events {
				if f := e["fixed"]; f != "" {
					a.fixed = append(a.fixed, fixedIn{af.Package.Name, af.Package.Ecosystem, f})
					break ranges
				}
			}
		}
	}
	return a
}

func (v osvVuln) title() string {
	t := v.Summary
	if t == "" {
		t, _, _ = strings.Cut(strings.TrimSpace(v.Details), "\n")
	}
	if len(t) > 160 {
		t = strings.ToValidUTF8(t[:157], "") + "..." // never half a rune
	}
	return t
}

func (o *OSV) base() string {
	if o.Base != "" {
		return strings.TrimSuffix(o.Base, "/")
	}
	return "https://api.osv.dev"
}

func (o *OSV) post(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base()+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return o.do(req, out, 32<<20)
}

func (o *OSV) do(req *http.Request, out any, limit int64) error {
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("osv.dev answered %s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(out)
}

// query returns the vulnerability ids affecting each package.
func (o *OSV) query(ctx context.Context, ecosystem string, pkgs []Package) ([][]string, error) {
	out := make([][]string, len(pkgs))
	for start := 0; start < len(pkgs); start += osvBatch {
		end := min(start+osvBatch, len(pkgs))
		type q struct {
			Package struct {
				Name      string `json:"name"`
				Ecosystem string `json:"ecosystem"`
			} `json:"package"`
			Version string `json:"version"`
		}
		qs := make([]q, 0, end-start)
		for _, p := range pkgs[start:end] {
			var x q
			x.Package.Name, x.Package.Ecosystem, x.Version = p.Name, ecosystem, p.Version
			qs = append(qs, x)
		}
		var res struct {
			Results []struct {
				Vulns []struct {
					ID string `json:"id"`
				} `json:"vulns"`
			} `json:"results"`
		}
		if err := o.post(ctx, "/v1/querybatch", map[string]any{"queries": qs}, &res); err != nil {
			return nil, err
		}
		for i, r := range res.Results {
			if start+i >= len(out) {
				break
			}
			for _, v := range r.Vulns {
				out[start+i] = append(out[start+i], v.ID)
			}
		}
	}
	return out, nil
}

// advisory fetches one advisory, from the cache when fresh.
func (o *OSV) advisory(ctx context.Context, id string) (advisory, error) {
	o.mu.Lock()
	a, ok := o.cache[id]
	o.mu.Unlock()
	if ok && time.Since(a.at) < osvCacheFor {
		return a, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.base()+"/v1/vulns/"+url.PathEscape(id), nil)
	if err != nil {
		return advisory{}, err
	}
	var v osvVuln
	if err := o.do(req, &v, osvMaxDetail); err != nil {
		return advisory{}, err
	}
	a = v.advisory()
	a.at = time.Now()
	o.mu.Lock()
	if o.cache == nil {
		o.cache = map[string]advisory{}
	}
	o.cache[id] = a
	o.mu.Unlock()
	return a, nil
}

// prune drops stale advisories, once per scan rather than per fetch.
func (o *OSV) prune() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, a := range o.cache {
		if time.Since(a.at) >= osvCacheFor {
			delete(o.cache, k)
		}
	}
}

// Scan looks up pkgs of an image running os.
func (o *OSV) Scan(ctx context.Context, os OS, pkgs []Package) (Summary, error) {
	eco := os.Ecosystem()
	if eco == "" {
		return Summary{}, fmt.Errorf("osv.dev has no advisories for %s", os.ID)
	}
	o.prune()
	ids, err := o.query(ctx, eco, pkgs)
	if err != nil {
		return Summary{}, err
	}
	// Each advisory is fetched once, however many packages it names.
	var unique []string
	advs := map[string]advisory{}
	for _, list := range ids {
		for _, id := range list {
			if _, ok := advs[id]; !ok {
				advs[id] = advisory{}
				unique = append(unique, id)
			}
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	ch := make(chan string)
	for range min(osvWorkers, len(unique)) {
		wg.Go(func() {
			for id := range ch {
				a, err := o.advisory(ctx, id)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
					cancel() // the scan fails: stop the other fetches
				}
				advs[id] = a
				mu.Unlock()
			}
		})
	}
feed:
	for _, id := range unique {
		select {
		case ch <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(ch)
	wg.Wait()
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	if firstErr != nil {
		return Summary{}, firstErr
	}
	var list []Vuln
	for i, l := range ids {
		for _, id := range l {
			a := advs[id]
			list = append(list, Vuln{ID: id, Package: pkgs[i].Name, Installed: pkgs[i].Version,
				Fixed: a.fixedFor(pkgs[i].Name, eco), Severity: a.severity, Title: a.title})
		}
	}
	s := Summarize("osv", list)
	s.OS, s.Packages = os.Pretty, len(pkgs)
	return s, nil
}
