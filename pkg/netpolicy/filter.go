/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"encoding/binary"
	"io"
	"net"
	"time"
)

const (
	ListenAddress   = "127.0.0.1:53"
	Nameserver      = "127.0.0.1"
	upstreamTimeout = 5 * time.Second
	maxMessage      = 65535
)

type Granter interface {
	Allow(ip net.IP, ttl uint32)
}

type Filter struct {
	Domains  []string
	Upstream string
	Granter  Granter
}

func (f *Filter) Answer(query []byte, exchange func([]byte) ([]byte, error)) []byte {
	name, _, err := Question(query)
	if err != nil || !Allowed(f.Domains, name) {
		return Refuse(query)
	}
	reply, err := exchange(query)
	if err != nil {
		return nil
	}
	if records, parseErr := Answers(reply); parseErr == nil && f.Granter != nil {
		for _, record := range records {
			f.Granter.Allow(record.IP, record.TTL)
		}
	}
	return reply
}

func (f *Filter) udpExchange(query []byte) ([]byte, error) {
	conn, err := net.DialTimeout("udp", f.Upstream, upstreamTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(upstreamTimeout))
	if _, err = conn.Write(query); err != nil {
		return nil, err
	}
	reply := make([]byte, maxMessage)
	n, err := conn.Read(reply)
	if err != nil {
		return nil, err
	}
	return reply[:n], nil
}

func (f *Filter) tcpExchange(query []byte) ([]byte, error) {
	conn, err := net.DialTimeout("tcp", f.Upstream, upstreamTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(upstreamTimeout))
	if err = writeFramed(conn, query); err != nil {
		return nil, err
	}
	return readFramed(conn)
}

func writeFramed(w io.Writer, msg []byte) error {
	frame := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(frame, uint16(len(msg)))
	copy(frame[2:], msg)
	_, err := w.Write(frame)
	return err
}

func readFramed(r io.Reader) ([]byte, error) {
	size := make([]byte, 2)
	if _, err := io.ReadFull(r, size); err != nil {
		return nil, err
	}
	msg := make([]byte, binary.BigEndian.Uint16(size))
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

func (f *Filter) ServeUDP(conn net.PacketConn) error {
	buffer := make([]byte, maxMessage)
	for {
		n, peer, err := conn.ReadFrom(buffer)
		if err != nil {
			return err
		}
		query := append([]byte{}, buffer[:n]...)
		go func() {
			if reply := f.Answer(query, f.udpExchange); reply != nil {
				_, _ = conn.WriteTo(reply, peer)
			}
		}()
	}
}

func (f *Filter) ServeTCP(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * upstreamTimeout))
			query, err := readFramed(conn)
			if err != nil {
				return
			}
			if reply := f.Answer(query, f.tcpExchange); reply != nil {
				_ = writeFramed(conn, reply)
			}
		}()
	}
}
