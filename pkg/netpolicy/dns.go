/*
 * Copyright (c) 2026 Fabricators and Mirko Brombin <brombin94@gmail.com>
 * SPDX-License-Identifier: LGPL-2.1-only
 */
package netpolicy

import (
	"encoding/binary"
	"errors"
	"net"
	"strings"
)

const (
	typeA       = 1
	typeAAAA    = 28
	classIN     = 1
	headerSize  = 12
	rcodeRefuse = 5
)

var errMalformed = errors.New("malformed DNS message")

type Record struct {
	IP  net.IP
	TTL uint32
}

func readName(msg []byte, offset int) (string, int, error) {
	labels := []string{}
	next := -1
	for jumps := 0; jumps < 32; {
		if offset >= len(msg) {
			return "", 0, errMalformed
		}
		length := int(msg[offset])
		switch {
		case length == 0:
			if next < 0 {
				next = offset + 1
			}
			return strings.Join(labels, "."), next, nil
		case length&0xC0 == 0xC0:
			if offset+1 >= len(msg) {
				return "", 0, errMalformed
			}
			if next < 0 {
				next = offset + 2
			}
			offset = int(binary.BigEndian.Uint16(msg[offset:]) & 0x3FFF)
			jumps++
		case length&0xC0 != 0:
			return "", 0, errMalformed
		default:
			if offset+1+length > len(msg) {
				return "", 0, errMalformed
			}
			labels = append(labels, string(msg[offset+1:offset+1+length]))
			offset += 1 + length
		}
	}
	return "", 0, errMalformed
}

func Question(msg []byte) (string, uint16, error) {
	if len(msg) < headerSize || binary.BigEndian.Uint16(msg[4:]) != 1 {
		return "", 0, errMalformed
	}
	name, next, err := readName(msg, headerSize)
	if err != nil || next+4 > len(msg) {
		return "", 0, errMalformed
	}
	return name, binary.BigEndian.Uint16(msg[next:]), nil
}

func Refuse(query []byte) []byte {
	if len(query) < headerSize {
		return nil
	}
	_, next, err := readName(query, headerSize)
	end := len(query)
	if err == nil && next+4 <= len(query) {
		end = next + 4
	}
	reply := append([]byte{}, query[:end]...)
	reply[2] = 0x80 | (query[2] & 0x79)
	reply[3] = 0x80 | rcodeRefuse
	binary.BigEndian.PutUint16(reply[6:], 0)
	binary.BigEndian.PutUint16(reply[8:], 0)
	binary.BigEndian.PutUint16(reply[10:], 0)
	if err != nil {
		binary.BigEndian.PutUint16(reply[4:], 0)
		reply = reply[:headerSize]
	}
	return reply
}

func Answers(msg []byte) ([]Record, error) {
	if len(msg) < headerSize {
		return nil, errMalformed
	}
	questions := int(binary.BigEndian.Uint16(msg[4:]))
	answers := int(binary.BigEndian.Uint16(msg[6:]))
	offset := headerSize
	for i := 0; i < questions; i++ {
		_, next, err := readName(msg, offset)
		if err != nil || next+4 > len(msg) {
			return nil, errMalformed
		}
		offset = next + 4
	}
	records := []Record{}
	for i := 0; i < answers; i++ {
		_, next, err := readName(msg, offset)
		if err != nil || next+10 > len(msg) {
			return nil, errMalformed
		}
		kind := binary.BigEndian.Uint16(msg[next:])
		class := binary.BigEndian.Uint16(msg[next+2:])
		ttl := binary.BigEndian.Uint32(msg[next+4:])
		length := int(binary.BigEndian.Uint16(msg[next+8:]))
		data := next + 10
		if data+length > len(msg) {
			return nil, errMalformed
		}
		if class == classIN && kind == typeA && length == 4 {
			records = append(records, Record{IP: net.IP(append([]byte{}, msg[data:data+4]...)), TTL: ttl})
		}
		if class == classIN && kind == typeAAAA && length == 16 {
			records = append(records, Record{IP: net.IP(append([]byte{}, msg[data:data+16]...)), TTL: ttl})
		}
		offset = data + length
	}
	return records, nil
}
