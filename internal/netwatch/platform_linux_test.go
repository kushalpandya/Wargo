// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import "testing"

func TestDefaultRoute(t *testing.T) {
	route := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
		"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" +
		"wlan0\t00000000\t6400000A\t0003\t0\t0\t600\t00000000\t0\t0\t0\n"
	iface, gw := defaultRoute([]byte(route))
	if iface != "wlan0" || gw != "10.0.0.100" {
		t.Fatalf("got %q %q", iface, gw)
	}
	if iface, _ := defaultRoute([]byte("Iface\tDestination\n")); iface != "" {
		t.Fatal("route without a default")
	}
	if !validIface("wlan0") || validIface("a b") || validIface("../x") || validIface("") || validIface("-x") || validIface("..") {
		t.Fatal("validIface")
	}
}
