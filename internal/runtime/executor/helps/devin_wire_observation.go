package helps

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"hash"
)

// Observation never changes the selected text or the client response. These limits
// bound the independent reference, two hypothetical reconstructions, and last message.
const devinWireObservationByteLimit = devinJSONLimit
const devinWireObservationFieldLimit = 65536

type devinWireObservation struct {
	digest           hash.Hash
	reference        []byte
	deduplicated     []byte
	desnapshotted    []byte
	previous         []byte
	unknown          string
	messages         int
	compressed       int
	textMessages     int
	textFields       int
	emptyFields      int
	fields           int
	textBytes        int
	equalMessages    int
	prefixMessages   int
	sawEOS           bool
	compared         bool
	equal            bool
	accumulatedBytes int
}

// ObserveWireFrame receives exactly the payload returned by ReadConnectFrame,
// after Connect gzip decoding and before the normal Devin semantic parser.
func (s *DevinStructuredOutput) ObserveWireFrame(flag byte, payload []byte) {
	if s == nil || s.wireObservation == nil {
		return
	}
	s.wireObservation.observe(flag, payload)
}

func (o *devinWireObservation) stop(reason string) {
	if o.unknown == "" {
		o.unknown = reason
	}
	o.reference = nil
	o.deduplicated = nil
	o.desnapshotted = nil
	o.previous = nil
}

func (o *devinWireObservation) observe(flag byte, payload []byte) {
	if flag != ConnectFlagData && flag != ConnectFlagCompressed && flag != ConnectFlagEndStream && flag != (ConnectFlagCompressed|ConnectFlagEndStream) {
		o.stop("unsupported_connect_flag")
		return
	}
	if flag&ConnectFlagEndStream != 0 {
		o.sawEOS = true
		return
	}
	if o.unknown != "" {
		return
	}
	if flag != ConnectFlagData && flag != ConnectFlagCompressed {
		o.stop("unsupported_connect_flag")
		return
	}
	o.messages++
	if o.messages > 8192 {
		o.stop("observation_limit")
		return
	}
	if flag&ConnectFlagCompressed != 0 {
		o.compressed++
	}
	var message []byte
	textFields := 0
	// This is intentionally independent of ParseDevinFrame and protowire.
	// Metadata is skipped by wire encoding, including both native timestamp forms.
	for pos := 0; pos < len(payload); {
		o.fields++
		if o.fields > devinWireObservationFieldLimit {
			o.stop("observation_limit")
			return
		}
		tag, n := binary.Uvarint(payload[pos:])
		if n <= 0 || tag>>3 == 0 || tag>>3 > (1<<29)-1 {
			o.stop("invalid_wire")
			return
		}
		pos += n
		number, kind := tag>>3, tag&7
		if number == 3 && kind != 2 {
			o.stop("unmapped_text_encoding")
			return
		}
		switch kind {
		case 0:
			_, n = binary.Uvarint(payload[pos:])
			if n <= 0 {
				o.stop("invalid_wire")
				return
			}
			pos += n
		case 1, 5:
			width := 8
			if kind == 5 {
				width = 4
			}
			if len(payload)-pos < width {
				o.stop("invalid_wire")
				return
			}
			pos += width
		case 2:
			length, n := binary.Uvarint(payload[pos:])
			if n <= 0 {
				o.stop("invalid_wire")
				return
			}
			pos += n
			if length > uint64(len(payload)-pos) {
				o.stop("invalid_wire")
				return
			}
			value := payload[pos : pos+int(length)]
			pos += int(length)
			if number == 3 {
				textFields++
				if len(value) == 0 {
					o.emptyFields++
				}
				if len(value) > devinWireObservationByteLimit-len(message) {
					o.stop("observation_limit")
					return
				}
				message = appendDevinObservedText(message, value)
			}
		default:
			o.stop("unsupported_wire_encoding")
			return
		}
	}
	o.textFields += textFields
	if textFields == 0 {
		return
	}
	o.textMessages++
	o.textBytes += len(message)
	if o.textBytes > devinWireObservationByteLimit {
		o.stop("observation_limit")
		return
	}
	_, _ = o.digest.Write(message)
	o.reference = appendDevinObservedText(o.reference, message)
	if len(message) == 0 {
		return
	}
	// Empty fields and equal text are observations, never proof of a replay.
	identical := len(message) > 0 && len(o.previous) > 0 && bytes.Equal(message, o.previous)
	growing := len(o.previous) > 0 && len(message) > len(o.previous) && bytes.HasPrefix(message, o.previous)
	if identical {
		o.equalMessages++
	} else {
		o.deduplicated = appendDevinObservedText(o.deduplicated, message)
	}
	if growing {
		o.prefixMessages++
		o.desnapshotted = appendDevinObservedText(o.desnapshotted, message[len(o.previous):])
	} else if !identical {
		o.desnapshotted = appendDevinObservedText(o.desnapshotted, message)
	}
	// Own the bytes; the caller may reuse or discard the frame payload.
	o.previous = message
}

// CompareWireContent runs against the exact string passed to strict validation.
// Only equality is retained for persistence; neither digest is ever serialized.
func (s *DevinStructuredOutput) CompareWireContent(content string) {
	if s == nil || s.wireObservation == nil {
		return
	}
	o := s.wireObservation
	o.compared = true
	o.accumulatedBytes = len(content)
	if o.unknown != "" {
		return
	}
	actual := sha256.Sum256([]byte(content))
	o.equal = o.textBytes == len(content) && bytes.Equal(o.digest.Sum(nil), actual[:])
}

// Cap spare allocation as well as logical bytes for every retained text sequence.
func appendDevinObservedText(destination, fragment []byte) []byte {
	if len(destination)+len(fragment) > cap(destination) {
		capacity := min(devinWireObservationByteLimit, max(len(destination)+len(fragment), max(256, cap(destination)*2)))
		grown := make([]byte, len(destination), capacity)
		copy(grown, destination)
		destination = grown
	}
	return append(destination, fragment...)
}
