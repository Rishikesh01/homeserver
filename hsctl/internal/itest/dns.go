package itest

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

// StartDNS runs a tiny authoritative DNS server on a local UDP port for the rest of the test and
// returns its address: each name in records answers its IPv4 address (and no IPv6 one); every other
// name doesn't exist (NXDOMAIN). Just enough DNS for a real resolver to ask it real questions.
func StartDNS(t testing.TB, records map[string]string) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if reply := dnsReply(buf[:n], records); reply != nil {
				_, _ = conn.WriteTo(reply, from)
			}
		}
	}()
	return conn.LocalAddr().String()
}

// dnsReply answers one query: its header and question echoed back, plus an A record when the name
// is known and an A was asked.
func dnsReply(q []byte, records map[string]string) []byte {
	if len(q) < 12 || binary.BigEndian.Uint16(q[4:6]) != 1 {
		return nil
	}
	var labels []string
	i := 12
	for i < len(q) && q[i] != 0 {
		l := int(q[i])
		if i+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[i+1:i+1+l]))
		i += 1 + l
	}
	if i+5 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[i+1 : i+3])
	question := q[12 : i+5]
	ip, known := records[strings.ToLower(strings.Join(labels, "."))]

	r := make([]byte, 12, 12+len(question)+16)
	copy(r[0:2], q[0:2])                  // ID
	r[2] = 0x84 | (q[2] & 0x01)           // QR, authoritative, RD as asked
	r[3] = 0x80                           // RA
	binary.BigEndian.PutUint16(r[4:6], 1) // one question
	if !known {
		r[3] |= 3 // NXDOMAIN
	}
	r = append(r, question...)
	if known && qtype == 1 {
		binary.BigEndian.PutUint16(r[6:8], 1) // one answer
		r = append(r, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
		r = append(r, net.ParseIP(ip).To4()...)
	}
	return r
}
