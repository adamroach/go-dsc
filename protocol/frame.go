package protocol

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

// Errors returned by Decode and Encode. Test for them with errors.Is.
var (
	// ErrShortFrame means a frame is too short to hold a code and checksum.
	ErrShortFrame = errors.New("protocol: frame too short")
	// ErrBadCode means a frame doesn't start with a 3-digit code.
	ErrBadCode = errors.New("protocol: command code is not 3 digits")
	// ErrChecksum means a frame's checksum doesn't match its contents.
	ErrChecksum = errors.New("protocol: checksum mismatch")
	// ErrMalformed means a frame's data doesn't fit its code's layout.
	ErrMalformed = errors.New("protocol: malformed message data")
	// ErrInvalidField means a message has a field value that can't be encoded.
	ErrInvalidField = errors.New("protocol: invalid field value")
)

// Message is one IT-100 message. Every generated message type implements it,
// as does [Raw]. Other packages may implement it to send messages this package
// doesn't know about.
type Message interface {
	// Code returns the message's command code.
	Code() Code
	// AppendData appends the message's data field (everything between the
	// code and the checksum) to dst.
	AppendData(dst []byte) ([]byte, error)
}

// Raw is a message with a code this package doesn't know. Data is the data
// field, undecoded.
type Raw struct {
	Command Code
	Data    string
}

// Code returns r.Command.
func (r Raw) Code() Code { return r.Command }

// AppendData appends r.Data to dst.
func (r Raw) AppendData(dst []byte) ([]byte, error) {
	w := fieldWriter{buf: dst}
	w.rest(r.Data, "Data")
	return w.result(r.Command)
}

// String formats the message for humans. Raw data may hold an access code if
// the code is an unknown command, so it is printed only for codes of 500 and
// above (messages from the IT-100).
func (r Raw) String() string {
	if !r.Command.FromPanel() {
		return fmt.Sprintf("Raw{Command:%v Data:%s}", r.Command, redacted)
	}
	return fmt.Sprintf("Raw{Command:%v Data:%q}", r.Command, r.Data)
}

// LogValue formats the message for log/slog, redacting Data as String does.
func (r Raw) LogValue() slog.Value {
	data := r.Data
	if !r.Command.FromPanel() {
		data = redacted
	}
	return slog.GroupValue(
		slog.String("type", "Raw"),
		slog.Int("code", int(r.Command)),
		slog.String("Data", data),
	)
}

const redacted = "<redacted>"

// DecodeError describes a frame whose code was valid but whose data didn't
// fit the code's layout. It wraps ErrMalformed.
type DecodeError struct {
	Code Code
	// Data is the undecoded data field. It may contain an access code, so
	// Error doesn't include it.
	Data string
	Err  error
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("protocol: decoding %v (%03d): %v", e.Code, uint16(e.Code), e.Err)
}

func (e *DecodeError) Unwrap() error { return e.Err }

// Checksum returns the IT-100 checksum of b: the sum of its bytes, mod 256.
func Checksum(b []byte) byte {
	var sum byte
	for _, c := range b {
		sum += c
	}
	return sum
}

const hexDigits = "0123456789ABCDEF"

// Encode returns m as a complete frame, ending in "\r\n".
func Encode(m Message) ([]byte, error) {
	return AppendFrame(make([]byte, 0, 16), m)
}

// AppendFrame appends m to dst as a complete frame, ending in "\r\n".
func AppendFrame(dst []byte, m Message) ([]byte, error) {
	c := m.Code()
	if c > 999 {
		return dst, fmt.Errorf("%w: code %d has more than 3 digits", ErrInvalidField, uint16(c))
	}
	start := len(dst)
	dst = append(dst, byte('0'+c/100), byte('0'+c/10%10), byte('0'+c%10))
	dst, err := m.AppendData(dst)
	if err != nil {
		return dst[:start], err
	}
	sum := Checksum(dst[start:])
	return append(dst, hexDigits[sum>>4], hexDigits[sum&0xF], '\r', '\n'), nil
}

// Decode parses one frame. A trailing "\r\n" or "\n" is optional. Frames from
// an IT-100 with time stamps turned on (TimeStampControl) start with
// "hh:mm:ss "; Decode skips that prefix.
//
// A frame with an unknown code decodes to [Raw]. A frame whose data doesn't
// fit its code's layout returns a *[DecodeError].
func Decode(frame []byte) (Message, error) {
	s := string(frame)
	s = strings.TrimSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\r")
	if hasTimeStamp(s) {
		s = s[len("hh:mm:ss "):]
	}
	if strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("%w: embedded line break", ErrMalformed)
	}
	if len(s) < 5 {
		return nil, fmt.Errorf("%w: %d bytes", ErrShortFrame, len(s))
	}
	body, sumText := s[:len(s)-2], s[len(s)-2:]

	var code Code
	for i := range 3 {
		c := body[i]
		if c < '0' || c > '9' {
			return nil, ErrBadCode
		}
		code = code*10 + Code(c-'0')
	}

	want, err := strconv.ParseUint(sumText, 16, 8)
	if err != nil {
		return nil, fmt.Errorf("%w: %q is not a hex checksum", ErrChecksum, sumText)
	}
	if got := Checksum([]byte(body)); got != byte(want) {
		return nil, fmt.Errorf("%w: frame says %02X, contents sum to %02X", ErrChecksum, want, got)
	}
	return decodeData(code, body[3:])
}

// hasTimeStamp reports whether s starts with "hh:mm:ss ".
func hasTimeStamp(s string) bool {
	if len(s) < 9 || s[2] != ':' || s[5] != ':' || s[8] != ' ' {
		return false
	}
	for _, i := range []int{0, 1, 3, 4, 6, 7} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
