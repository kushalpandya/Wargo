// SPDX-License-Identifier: AGPL-3.0-only

package netwatch

import "testing"

func TestParseRoute(t *testing.T) {
	out := "   route to: default\ndestination: default\n       mask: default\n    gateway: 10.0.0.1\n  interface: en0\n      flags: <UP,GATEWAY,DONE,STATIC,PRCLONING,GLOBAL>\n"
	if iface, gw := parseRoute([]byte(out)); iface != "en0" || gw != "10.0.0.1" {
		t.Fatalf("got %q %q", iface, gw)
	}
}

func TestServiceFor(t *testing.T) {
	out := `An asterisk (*) denotes that a network service is disabled.
(1) USB 10/100/1000 LAN
(Hardware Port: USB 10/100/1000 LAN, Device: en5)

(*) Wi-Fi
(Hardware Port: Wi-Fi, Device: en0)

(3) Thunderbolt Bridge
(Hardware Port: Thunderbolt Bridge, Device: bridge0)

(4) Ethernet
(Hardware Port: Ethernet, Device: en1)
`
	list := parseServices([]byte(out))
	if len(list) != 4 || list[0].name != "USB 10/100/1000 LAN" || list[0].device != "en5" || list[1].enabled || !list[3].enabled {
		t.Fatalf("parsed %+v", list)
	}
	for iface, want := range map[string]string{"en1": "Ethernet", "": "USB 10/100/1000 LAN", "en0": "", "bridge0": "Thunderbolt Bridge"} {
		got, ok := serviceFor(list, iface)
		if got.name != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", iface, got.name, ok, want)
		}
	}
}
