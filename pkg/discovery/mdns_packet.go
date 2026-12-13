// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025 KeibiSoft S.R.L.

package discovery

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"unicode"
)

const (
	mdnsAddr    = "224.0.0.251:5353"
	mdnsService = "_keibidrop._tcp.local."
	mdnsDomain  = "local."

	dnsFlagQR = 0x8000
	dnsFlagAA = 0x0400

	dnsTypePTR  = 12
	dnsTypeSRV  = 33
	dnsTypeTXT  = 16
	dnsTypeA    = 1
	dnsTypeAAAA = 28
	dnsClassIN  = 1

	dnsMaxNameDepth = 10
	dnsHeaderLen    = 12
)

type dnsHeader struct {
	ID      uint16
	Flags   uint16
	QDCount uint16
	ANCount uint16
	NSCount uint16
	ARCount uint16
}

func (h *dnsHeader) marshal(buf []byte) {
	binary.BigEndian.PutUint16(buf[0:], h.ID)
	binary.BigEndian.PutUint16(buf[2:], h.Flags)
	binary.BigEndian.PutUint16(buf[4:], h.QDCount)
	binary.BigEndian.PutUint16(buf[6:], h.ANCount)
	binary.BigEndian.PutUint16(buf[8:], h.NSCount)
	binary.BigEndian.PutUint16(buf[10:], h.ARCount)
}

func (h *dnsHeader) unmarshal(buf []byte) error {
	if len(buf) < dnsHeaderLen {
		return fmt.Errorf("dns header too short: %d", len(buf))
	}
	h.ID = binary.BigEndian.Uint16(buf[0:])
	h.Flags = binary.BigEndian.Uint16(buf[2:])
	h.QDCount = binary.BigEndian.Uint16(buf[4:])
	h.ANCount = binary.BigEndian.Uint16(buf[6:])
	h.NSCount = binary.BigEndian.Uint16(buf[8:])
	h.ARCount = binary.BigEndian.Uint16(buf[10:])
	return nil
}

type dnsQuestion struct {
	Name  string
	Type  uint16
	Class uint16
}

type dnsRecord struct {
	Name  string
	Type  uint16
	Class uint16
	TTL   uint32
	RData []byte

	PtrName   string
	SrvPort   uint16
	SrvTarget string
	AAddr     net.IP
	// Txt holds a TXT record's key=value strings (0.6.0: name and kind).
	Txt map[string]string
}

type dnsMessage struct {
	Header     dnsHeader
	Questions  []dnsQuestion
	Answers    []dnsRecord
	Additional []dnsRecord
}

func dnsNameEncode(name string) []byte {
	if name == "." || name == "" {
		return []byte{0}
	}
	name = strings.TrimSuffix(name, ".")
	labels := strings.Split(name, ".")
	var buf []byte
	for _, label := range labels {
		if len(label) > 63 {
			label = label[:63]
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0)
	return buf
}

func dnsNameDecode(buf []byte, offset int) (string, int, error) {
	if offset >= len(buf) {
		return "", offset, fmt.Errorf("name offset %d past end %d", offset, len(buf))
	}
	var labels []string
	startOffset := offset
	jumped := false
	returnOffset := 0
	depth := 0

	for {
		if depth > dnsMaxNameDepth {
			return "", offset, fmt.Errorf("name pointer loop at offset %d", offset)
		}
		if offset >= len(buf) {
			return "", offset, fmt.Errorf("name truncated at offset %d", offset)
		}

		length := int(buf[offset])

		if length == 0 {
			if !jumped {
				returnOffset = offset + 1
			}
			break
		}

		if length&0xC0 == 0xC0 {
			if offset+1 >= len(buf) {
				return "", offset, fmt.Errorf("name pointer truncated at offset %d", offset)
			}
			ptr := int(binary.BigEndian.Uint16(buf[offset:offset+2]) & 0x3FFF)
			if ptr >= startOffset && !jumped {
				return "", offset, fmt.Errorf("name pointer forward reference at offset %d", offset)
			}
			if !jumped {
				returnOffset = offset + 2
				jumped = true
			}
			offset = ptr
			depth++
			continue
		}

		offset++
		end := offset + length
		if end > len(buf) {
			return "", offset, fmt.Errorf("name label truncated: need %d bytes at offset %d", length, offset)
		}
		labels = append(labels, string(buf[offset:end]))
		offset = end
	}

	return strings.Join(labels, ".") + ".", returnOffset, nil
}

func dnsMessageMarshal(msg *dnsMessage) ([]byte, error) {
	buf := make([]byte, dnsHeaderLen, 512)
	msg.Header.QDCount = uint16(len(msg.Questions))
	msg.Header.ANCount = uint16(len(msg.Answers))
	msg.Header.ARCount = uint16(len(msg.Additional))
	msg.Header.marshal(buf)

	for _, q := range msg.Questions {
		buf = append(buf, dnsNameEncode(q.Name)...)
		buf = binary.BigEndian.AppendUint16(buf, q.Type)
		buf = binary.BigEndian.AppendUint16(buf, q.Class)
	}

	appendRecords := func(records []dnsRecord) {
		for _, r := range records {
			buf = append(buf, dnsNameEncode(r.Name)...)
			buf = binary.BigEndian.AppendUint16(buf, r.Type)
			buf = binary.BigEndian.AppendUint16(buf, r.Class)
			buf = binary.BigEndian.AppendUint32(buf, r.TTL)
			buf = binary.BigEndian.AppendUint16(buf, uint16(len(r.RData)))
			buf = append(buf, r.RData...)
		}
	}

	appendRecords(msg.Answers)
	appendRecords(msg.Additional)

	return buf, nil
}

func dnsMessageParse(buf []byte) (*dnsMessage, error) {
	if len(buf) < dnsHeaderLen {
		return nil, fmt.Errorf("message too short: %d bytes", len(buf))
	}

	msg := &dnsMessage{}
	if err := msg.Header.unmarshal(buf); err != nil {
		return nil, err
	}

	offset := dnsHeaderLen

	for i := 0; i < int(msg.Header.QDCount); i++ {
		name, newOff, err := dnsNameDecode(buf, offset)
		if err != nil {
			return nil, fmt.Errorf("question %d name: %w", i, err)
		}
		offset = newOff
		if offset+4 > len(buf) {
			return nil, fmt.Errorf("question %d type/class truncated", i)
		}
		q := dnsQuestion{
			Name:  name,
			Type:  binary.BigEndian.Uint16(buf[offset:]),
			Class: binary.BigEndian.Uint16(buf[offset+2:]),
		}
		offset += 4
		msg.Questions = append(msg.Questions, q)
	}

	parseRecords := func(count int) ([]dnsRecord, error) {
		var records []dnsRecord
		for i := 0; i < count; i++ {
			name, newOff, err := dnsNameDecode(buf, offset)
			if err != nil {
				return nil, fmt.Errorf("record %d name: %w", i, err)
			}
			offset = newOff
			if offset+10 > len(buf) {
				return nil, fmt.Errorf("record %d header truncated", i)
			}
			r := dnsRecord{
				Name:  name,
				Type:  binary.BigEndian.Uint16(buf[offset:]),
				Class: binary.BigEndian.Uint16(buf[offset+2:]),
				TTL:   binary.BigEndian.Uint32(buf[offset+4:]),
			}
			rdLen := int(binary.BigEndian.Uint16(buf[offset+8:]))
			offset += 10
			if offset+rdLen > len(buf) {
				return nil, fmt.Errorf("record %d rdata truncated", i)
			}
			r.RData = buf[offset : offset+rdLen]

			switch r.Type {
			case dnsTypePTR:
				ptrName, _, err := dnsNameDecode(buf, offset)
				if err == nil {
					r.PtrName = ptrName
				}
			case dnsTypeSRV:
				if rdLen >= 6 {
					r.SrvPort = binary.BigEndian.Uint16(buf[offset+4:])
					target, _, err := dnsNameDecode(buf, offset+6)
					if err == nil {
						r.SrvTarget = target
					}
				}
			case dnsTypeA:
				if rdLen == 4 {
					r.AAddr = net.IP(buf[offset : offset+4])
				}
			case dnsTypeTXT:
				r.Txt = parseTXTRData(buf[offset : offset+rdLen])
			case dnsTypeAAAA:
				if rdLen == 16 {
					r.AAddr = net.IP(buf[offset : offset+16])
				}
			}

			offset += rdLen
			records = append(records, r)
		}
		return records, nil
	}

	answers, err := parseRecords(int(msg.Header.ANCount))
	if err != nil {
		return nil, fmt.Errorf("answers: %w", err)
	}
	msg.Answers = answers

	additional, err := parseRecords(int(msg.Header.ARCount) + int(msg.Header.NSCount))
	if err != nil {
		return nil, fmt.Errorf("additional: %w", err)
	}
	msg.Additional = additional

	return msg, nil
}

func buildPTRQuery(service string) ([]byte, error) {
	msg := &dnsMessage{
		Questions: []dnsQuestion{{Name: service, Type: dnsTypePTR, Class: dnsClassIN}},
	}
	return dnsMessageMarshal(msg)
}

func buildServiceResponse(instanceName, hostname string, port uint16, ip net.IP, ttl uint32) ([]byte, error) {
	return buildServiceResponseTXT(instanceName, hostname, port, ip, ttl, nil)
}

// buildServiceResponseTXT is buildServiceResponse with a TXT record (RFC 6763
// section 6) carrying txt's key=value pairs, when txt is not empty. 0.6.0
// sends name and kind in it, so a nearby device shows by its name.
func buildServiceResponseTXT(instanceName, hostname string, port uint16, ip net.IP, ttl uint32, txt map[string]string) ([]byte, error) {
	fullInstance := instanceName + "." + mdnsService

	ptrRData := dnsNameEncode(fullInstance)
	srvRData := makeSRVRData(0, 0, port, hostname+"."+mdnsDomain)
	aRData := ip.To4()
	if aRData == nil {
		return nil, fmt.Errorf("invalid IPv4 address")
	}

	msg := &dnsMessage{
		Header: dnsHeader{Flags: dnsFlagQR | dnsFlagAA},
		Answers: []dnsRecord{
			{Name: mdnsService, Type: dnsTypePTR, Class: dnsClassIN, TTL: ttl, RData: ptrRData},
		},
		Additional: []dnsRecord{
			{Name: fullInstance, Type: dnsTypeSRV, Class: dnsClassIN, TTL: ttl, RData: srvRData},
			{Name: hostname + "." + mdnsDomain, Type: dnsTypeA, Class: dnsClassIN, TTL: ttl, RData: aRData},
		},
	}
	if txtRData := makeTXTRData(txt); txtRData != nil {
		msg.Additional = append(msg.Additional, dnsRecord{Name: fullInstance, Type: dnsTypeTXT, Class: dnsClassIN, TTL: ttl, RData: txtRData})
	}
	return dnsMessageMarshal(msg)
}

// txtKeys is the order TXT pairs are written in, so the record is stable.
var txtKeys = []string{"name", "kind"}

// makeTXTRData encodes key=value pairs as length-prefixed strings (RFC 6763
// section 6.1), each at most 255 bytes. Nil when there is nothing to say.
func makeTXTRData(txt map[string]string) []byte {
	var buf []byte
	for _, k := range txtKeys {
		v := cleanTXTValue(txt[k])
		if v == "" {
			continue
		}
		pair := k + "=" + v
		if len(pair) > 255 {
			pair = pair[:255]
		}
		buf = append(buf, byte(len(pair)))
		buf = append(buf, pair...)
	}
	return buf
}

// parseTXTRData decodes a TXT record's strings into key=value pairs. A string
// without "=" is kept with an empty value.
func parseTXTRData(rdata []byte) map[string]string {
	out := make(map[string]string)
	for off := 0; off < len(rdata); {
		n := int(rdata[off])
		off++
		if n == 0 || off+n > len(rdata) {
			break
		}
		k, v, _ := strings.Cut(string(rdata[off:off+n]), "=")
		if k != "" {
			out[strings.ToLower(k)] = v
		}
		off += n
	}
	return out
}

// cleanTXTValue keeps a TXT value printable and short: control characters
// dropped, white space folded, 64 bytes at most.
func cleanTXTValue(v string) string {
	var b strings.Builder
	space := false
	for _, r := range v {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r):
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

func makeSRVRData(priority, weight, port uint16, target string) []byte {
	var buf []byte
	buf = binary.BigEndian.AppendUint16(buf, priority)
	buf = binary.BigEndian.AppendUint16(buf, weight)
	buf = binary.BigEndian.AppendUint16(buf, port)
	buf = append(buf, dnsNameEncode(target)...)
	return buf
}
