// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"
)

// probeTimeout bounds each dial and lookup.
const probeTimeout = 3 * time.Second

// probes are the outside checks, replaceable in tests.
type probes struct {
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	resolve func(ctx context.Context, host string) ([]string, error)
}

func defaultProbes() probes {
	d := &net.Dialer{Timeout: probeTimeout}
	return probes{dial: d.DialContext, resolve: net.DefaultResolver.LookupHost}
}

// Well-known addresses and names, from two independent operators each.
var (
	internetAddrs = []string{"1.1.1.1:443", "9.9.9.9:443"}
	dnsNames      = []string{"cloudflare.com", "quad9.net"}
)

// answers reports whether something at addr answered: a refused
// connection counts, the host is there.
func (p probes) answers(ctx context.Context, addr string) bool {
	c, err := p.dial(ctx, "tcp", addr)
	if err == nil {
		c.Close()
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

// anyAnswers dials addrs at once, so a silent network costs one timeout
// rather than one per address.
func (p probes) anyAnswers(ctx context.Context, addrs []string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	res := make(chan bool, len(addrs))
	for _, a := range addrs {
		go func() { res <- p.answers(ctx, a) }()
	}
	for range addrs {
		if <-res {
			return true
		}
	}
	return false
}

func (p probes) resolves(ctx context.Context) bool {
	for _, n := range dnsNames {
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		addrs, err := p.resolve(ctx, n)
		cancel()
		if err == nil && len(addrs) > 0 {
			return true
		}
	}
	return false
}

// steps runs the checks after the link: router, internet, DNS. The
// internet is tried by address before names, so a DNS failure is told
// apart from no internet at all.
func (p probes) steps(ctx context.Context, r Result) Result {
	internet := p.anyAnswers(ctx, internetAddrs)
	// A router that answers nothing but passes traffic is fine.
	if !internet && r.Gateway != "" && !p.anyAnswers(ctx, []string{net.JoinHostPort(r.Gateway, "53"), net.JoinHostPort(r.Gateway, "80"), net.JoinHostPort(r.Gateway, "443")}) {
		r.Step, r.Detail = StepRouter, "The router at "+r.Gateway+" does not answer."
		return r
	}
	if !internet {
		r.Step, r.Detail = StepInternet, "The router answers, but nothing past it does (1.1.1.1, 9.9.9.9)."
		return r
	}
	if !p.resolves(ctx) {
		r.Step, r.Detail = StepDNS, "The internet answers by address, but names can't be looked up."
		return r
	}
	r.OK = true
	return r
}
