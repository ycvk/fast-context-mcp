package search

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"strings"
	"unicode/utf8"
)

type ProtobufEncoder struct {
	chunks [][]byte
}

func (e *ProtobufEncoder) writeTag(field, wire int) {
	e.chunks = append(e.chunks, encodeVarint(uint64((field<<3)|wire)))
}

func (e *ProtobufEncoder) WriteVarint(field int, value uint64) {
	e.writeTag(field, 0)
	e.chunks = append(e.chunks, encodeVarint(value))
}

func (e *ProtobufEncoder) WriteString(field int, value string) {
	data := []byte(value)
	e.writeTag(field, 2)
	e.chunks = append(e.chunks, encodeVarint(uint64(len(data))), data)
}

func (e *ProtobufEncoder) WriteBytes(field int, value []byte) {
	e.writeTag(field, 2)
	e.chunks = append(e.chunks, encodeVarint(uint64(len(value))), value)
}

func (e *ProtobufEncoder) WriteMessage(field int, sub *ProtobufEncoder) {
	data := sub.Bytes()
	e.writeTag(field, 2)
	e.chunks = append(e.chunks, encodeVarint(uint64(len(data))), data)
}

func (e *ProtobufEncoder) Bytes() []byte {
	total := 0
	for _, c := range e.chunks {
		total += len(c)
	}
	buf := make([]byte, 0, total)
	for _, c := range e.chunks {
		buf = append(buf, c...)
	}
	return buf
}

func encodeVarint(value uint64) []byte {
	out := make([]byte, 0, 10)
	for value > 0x7f {
		out = append(out, byte((value&0x7f)|0x80))
		value >>= 7
	}
	out = append(out, byte(value&0x7f))
	return out
}

func decodeVarint(data []byte, offset int) (value uint64, next int, ok bool) {
	shift := 0
	v := uint64(0)
	i := offset
	for i < len(data) {
		b := data[i]
		i++
		v |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return v, i, true
		}
		shift += 7
		if shift > 63 {
			return 0, offset, false
		}
	}
	return 0, offset, false
}

func extractStrings(data []byte) []string {
	out := make([]string, 0, 32)
	i := 0
	for i < len(data) {
		tag, ni, ok := decodeVarint(data, i)
		if !ok {
			break
		}
		i = ni
		wire := int(tag & 0x7)

		switch wire {
		case 0:
			_, ni, ok = decodeVarint(data, i)
			if !ok {
				return out
			}
			i = ni
		case 1:
			i += 8
		case 2:
			length, ni, ok := decodeVarint(data, i)
			if !ok {
				return out
			}
			i = ni
			if i+int(length) > len(data) {
				return out
			}
			raw := data[i : i+int(length)]
			i += int(length)
			if utf8.Valid(raw) {
				s := string(raw)
				if len(s) > 5 {
					out = append(out, s)
				}
			}
		case 5:
			i += 4
		default:
			return out
		}
	}
	return out
}

func connectFrameEncode(protoBytes []byte, compress bool) ([]byte, error) {
	payload := protoBytes
	flag := byte(0)
	if compress {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		if _, err := gz.Write(protoBytes); err != nil {
			return nil, err
		}
		if err := gz.Close(); err != nil {
			return nil, err
		}
		payload = b.Bytes()
		flag = 1
	}

	header := make([]byte, 5)
	header[0] = flag
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	return append(header, payload...), nil
}

func connectFrameDecode(data []byte) [][]byte {
	frames := make([][]byte, 0, 4)
	i := 0
	for i+5 <= len(data) {
		flag := data[i]
		length := int(binary.BigEndian.Uint32(data[i+1 : i+5]))
		i += 5
		if i+length > len(data) {
			break
		}
		payload := data[i : i+length]
		i += length

		if flag == 1 || flag == 3 {
			reader, err := gzip.NewReader(bytes.NewReader(payload))
			if err == nil {
				unzipped, readErr := io.ReadAll(reader)
				_ = reader.Close()
				if readErr == nil {
					payload = unzipped
				}
			}
		}
		cp := make([]byte, len(payload))
		copy(cp, payload)
		frames = append(frames, cp)
	}
	return frames
}

func stripInvalidUTF8(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}

	var b strings.Builder
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			data = data[1:]
			continue
		}
		b.WriteRune(r)
		data = data[size:]
	}
	return b.String()
}
