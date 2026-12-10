package protocol

import (
	"fmt"
	"strings"
)

// fieldReader decodes data fields left to right. The first error sticks;
// later reads return zero values.
type fieldReader struct {
	data string
	pos  int
	err  error
}

func (r *fieldReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
	}
}

func (r *fieldReader) take(n int, field string) (string, bool) {
	if r.err != nil {
		return "", false
	}
	if left := len(r.data) - r.pos; left < n {
		r.fail("%s: want %d characters, have %d", field, n, left)
		return "", false
	}
	s := r.data[r.pos : r.pos+n]
	r.pos += n
	return s, true
}

func (r *fieldReader) digits(n int, field string) int {
	s, ok := r.take(n, field)
	if !ok {
		return 0
	}
	v, ok := parseDigits(s)
	if !ok {
		r.fail("%s: %q is not a %d-digit number", field, s, n)
	}
	return v
}

// temperature reads 3 digits holding a byte whose top bit is the sign
// (sign and magnitude): 0-127 are themselves, 128-255 are -0 to -127.
func (r *fieldReader) temperature(field string) int {
	v := r.digits(3, field)
	switch {
	case v > 255:
		r.fail("%s: %d is not a byte", field, v)
		return 0
	case v >= 128:
		return -(v - 128)
	}
	return v
}

func (r *fieldReader) boolean(field string) bool {
	s, ok := r.take(1, field)
	if !ok {
		return false
	}
	switch s {
	case "0":
		return false
	case "1":
		return true
	}
	r.fail("%s: %q is not 0 or 1", field, s)
	return false
}

func (r *fieldReader) char(field string) byte {
	s, ok := r.take(1, field)
	if !ok {
		return 0
	}
	return s[0]
}

func (r *fieldReader) text(n int, field string) string {
	s, _ := r.take(n, field)
	return s
}

func (r *fieldReader) rest() string {
	if r.err != nil {
		return ""
	}
	s := r.data[r.pos:]
	r.pos = len(r.data)
	return s
}

func (r *fieldReader) lenText(n int, field string) string {
	length := r.digits(n, field+" length")
	return r.text(length, field)
}

func (r *fieldReader) time(field string) PanelTime {
	var t PanelTime
	t.Hour = r.digits(2, field+" hour")
	t.Minute = r.digits(2, field+" minute")
	t.Month = r.digits(2, field+" month")
	t.Day = r.digits(2, field+" day")
	t.Year = 2000 + r.digits(2, field+" year")
	return t
}

// done returns the first error, or an error if data is left over.
func (r *fieldReader) done(code Code) error {
	if r.err == nil && r.pos != len(r.data) {
		r.fail("%d unexpected trailing characters", len(r.data)-r.pos)
	}
	if r.err != nil {
		return &DecodeError{Code: code, Data: r.data, Err: r.err}
	}
	return nil
}

func parseDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	v := 0
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// fieldWriter encodes data fields left to right. The first error sticks.
type fieldWriter struct {
	buf []byte
	err error
}

func (w *fieldWriter) fail(format string, args ...any) {
	if w.err == nil {
		w.err = fmt.Errorf("%w: %s", ErrInvalidField, fmt.Sprintf(format, args...))
	}
}

func (w *fieldWriter) appendPadded(v, n int) {
	start := len(w.buf)
	for range n {
		w.buf = append(w.buf, '0')
	}
	for i := len(w.buf) - 1; i >= start && v > 0; i-- {
		w.buf[i] = byte('0' + v%10)
		v /= 10
	}
}

func pow10(n int) int {
	p := 1
	for range n {
		p *= 10
	}
	return p
}

func (w *fieldWriter) digits(v, n int, field string) {
	if w.err != nil {
		return
	}
	if v < 0 || v >= pow10(n) {
		w.fail("%s: %d doesn't fit in %d digits", field, v, n)
		return
	}
	w.appendPadded(v, n)
}

func (w *fieldWriter) temperature(v int, field string) {
	if w.err != nil {
		return
	}
	switch {
	case v < -127 || v > 127:
		w.fail("%s: %d is outside -127 to 127", field, v)
	case v < 0:
		w.appendPadded(128-v, 3)
	default:
		w.appendPadded(v, 3)
	}
}

func (w *fieldWriter) boolean(v bool) {
	if w.err != nil {
		return
	}
	if v {
		w.buf = append(w.buf, '1')
	} else {
		w.buf = append(w.buf, '0')
	}
}

func (w *fieldWriter) char(c byte, field string) {
	if w.err != nil {
		return
	}
	if c == '\r' || c == '\n' {
		w.fail("%s: line break", field)
		return
	}
	w.buf = append(w.buf, c)
}

func (w *fieldWriter) rest(s, field string) {
	if w.err != nil {
		return
	}
	if strings.ContainsAny(s, "\r\n") {
		w.fail("%s: line break", field)
		return
	}
	w.buf = append(w.buf, s...)
}

func (w *fieldWriter) text(s string, n int, field string) {
	if w.err != nil {
		return
	}
	if len(s) != n {
		w.fail("%s: want %d characters, have %d", field, n, len(s))
		return
	}
	w.rest(s, field)
}

func (w *fieldWriter) lenText(s string, n int, field string) {
	w.digits(len(s), n, field+" length")
	w.rest(s, field)
}

func (w *fieldWriter) time(t PanelTime, field string) {
	w.digits(t.Hour, 2, field+" hour")
	w.digits(t.Minute, 2, field+" minute")
	w.digits(t.Month, 2, field+" month")
	w.digits(t.Day, 2, field+" day")
	if w.err == nil && (t.Year < 2000 || t.Year > 2099) {
		w.fail("%s: year %d is outside 2000-2099", field, t.Year)
		return
	}
	w.digits(t.Year-2000, 2, field+" year")
}

func (w *fieldWriter) result(code Code) ([]byte, error) {
	if w.err != nil {
		return w.buf, fmt.Errorf("protocol: encoding %v: %w", code, w.err)
	}
	return w.buf, nil
}
