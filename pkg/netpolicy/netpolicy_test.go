/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"encoding/binary"
	"net"
	"testing"
)

func query(name string, kind uint16) []byte {
	msg := []byte{0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range splitLabels(name) {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0, byte(kind>>8), byte(kind), 0, 1)
	return msg
}

func splitLabels(name string) []string {
	out := []string{}
	start := 0
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '.' {
			out = append(out, name[start:i])
			start = i + 1
		}
	}
	return out
}

func answer(q []byte, ip net.IP, ttl uint32) []byte {
	reply := append([]byte{}, q...)
	reply[2] = 0x81
	reply[3] = 0x80
	binary.BigEndian.PutUint16(reply[6:], 1)
	reply = append(reply, 0xC0, 12, 0, typeA, 0, classIN)
	t := make([]byte, 4)
	binary.BigEndian.PutUint32(t, ttl)
	reply = append(reply, t...)
	reply = append(reply, 0, 4)
	return append(reply, ip.To4()...)
}

type recorder struct{ ips []string }

func (r *recorder) Allow(ip net.IP, ttl uint32) { r.ips = append(r.ips, ip.String()) }

func TestAllowedMatchesSubdomains(t *testing.T) {
	domains, err := NormalizeDomains([]string{"Example.com.", "*.api.test"})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"example.com": true, "www.example.com": true, "badexample.com": false,
		"api.test": true, "v1.api.test": true, "test": false,
	} {
		if Allowed(domains, name) != want {
			t.Fatalf("%s: want %v", name, want)
		}
	}
	if _, err = NormalizeDomain("bad domain"); err == nil {
		t.Fatal("accepted a domain with a space")
	}
}

func TestFilterRefusesOtherDomains(t *testing.T) {
	rec := &recorder{}
	f := &Filter{Domains: []string{"example.com"}, Granter: rec}
	called := false
	reply := f.Answer(query("evil.org", typeA), func(b []byte) ([]byte, error) {
		called = true
		return nil, nil
	})
	if called {
		t.Fatal("forwarded a refused query")
	}
	if len(reply) < headerSize || reply[3]&0x0F != rcodeRefuse || reply[2]&0x80 == 0 {
		t.Fatalf("not a refusal: %v", reply)
	}
	if name, _, err := Question(reply); err != nil || name != "evil.org" {
		t.Fatalf("refusal lost the question: %q %v", name, err)
	}
}

func TestFilterGrantsResolvedAddresses(t *testing.T) {
	rec := &recorder{}
	f := &Filter{Domains: []string{"example.com"}, Granter: rec}
	q := query("www.example.com", typeA)
	reply := f.Answer(q, func(b []byte) ([]byte, error) {
		return answer(b, net.ParseIP("93.184.216.34"), 300), nil
	})
	if reply == nil || len(rec.ips) != 1 || rec.ips[0] != "93.184.216.34" {
		t.Fatalf("granted %v", rec.ips)
	}
}

func TestAnswersRejectsTruncatedMessages(t *testing.T) {
	q := query("example.com", typeA)
	full := answer(q, net.ParseIP("1.2.3.4"), 60)
	if _, err := Answers(full[:len(full)-2]); err == nil {
		t.Fatal("accepted a truncated answer")
	}
	if _, _, err := Question([]byte{1, 2, 3}); err == nil {
		t.Fatal("accepted a short message")
	}
}

func TestRouteMessageLayout(t *testing.T) {
	msg := routeMessage(24, 0x405, 7, net.ParseIP("1.2.3.4").To4(), 32, net.ParseIP("10.0.2.2").To4(), 3)
	if int(binary.LittleEndian.Uint32(msg)) != len(msg) {
		t.Fatal("netlink length does not match the message")
	}
}

func TestEventSpotsTheDefaultRoute(t *testing.T) {
	def := routeMessage(24, 0, 1, net.IPv4zero.To4(), 0, net.ParseIP("10.0.2.2").To4(), 2)
	host := routeMessage(24, 0, 1, net.ParseIP("1.2.3.4").To4(), 32, net.ParseIP("10.0.2.2").To4(), 2)
	if Event(def) != eventDefaultRoute {
		t.Fatal("missed the default route")
	}
	if Event(host) != eventNone {
		t.Fatal("a host route must not trigger a reconcile")
	}
}
