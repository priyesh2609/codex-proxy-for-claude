package anthropictransport

import (
	"bytes"
	"strconv"

	"codex-proxy-for-claude/internal/provider"
)

// ObservationOutcome is the closed best-effort usage-observer result.
type ObservationOutcome string

const (
	ObservationNotApplicable ObservationOutcome = "not_applicable"
	ObservationRecorded      ObservationOutcome = "recorded"
	ObservationMissing       ObservationOutcome = "missing"
	ObservationOverflow      ObservationOutcome = "overflow"
	ObservationMalformed     ObservationOutcome = "malformed"
)

// Observation carries usage only when Outcome is ObservationRecorded; every
// other outcome suppresses the row and carries a zero Usage.
type Observation struct {
	Outcome ObservationOutcome
	Usage   provider.UsageObservation
}

// usageObserver sees relayed bytes after they are written downstream. It
// never influences the relay.
type usageObserver interface {
	Write(p []byte)
	Finish(status int, complete bool) Observation
}

const (
	usageInput = iota
	usageOutput
	usageCacheRead
	usageCacheWrite
	usageFieldCount
)

var usageFieldNames = [usageFieldCount]string{
	"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens",
}

type usageFields struct {
	vals    [usageFieldCount]int64
	present [usageFieldCount]bool
}

func recorded(v [usageFieldCount]int64, status int) Observation {
	return Observation{Outcome: ObservationRecorded, Usage: provider.UsageObservation{
		Input: v[usageInput], Output: v[usageOutput], CacheRead: v[usageCacheRead],
		CacheWrite: v[usageCacheWrite], Status: status,
	}}
}

func is2xx(status int) bool { return status >= 200 && status <= 299 }

// growAppend appends p to buf without exceeding max, zeroing any array it
// abandons. It reports false when the result would exceed max.
func growAppend(buf, p []byte, max int64) ([]byte, bool) {
	need := len(buf) + len(p)
	if int64(need) > max {
		return buf, false
	}
	if need > cap(buf) {
		nc := 2 * cap(buf)
		if nc < need {
			nc = need
		}
		if nc < 256 {
			nc = 256
		}
		if int64(nc) > max {
			nc = int(max)
		}
		nb := make([]byte, len(buf), nc)
		copy(nb, buf)
		clear(buf[:cap(buf)])
		buf = nb
	}
	return append(buf, p...), true
}

func zeroed(buf []byte) []byte {
	clear(buf[:cap(buf)])
	return nil
}

// ---- non-streaming capped tee ----

type nonstreamObserver struct {
	max      int64
	buf      []byte
	overflow bool
}

func newNonstreamObserver(max int64) *nonstreamObserver { return &nonstreamObserver{max: max} }

// Write tees at most max bytes; the first byte beyond it discards and zeroes
// the buffer and detaches accounting.
func (o *nonstreamObserver) Write(p []byte) {
	if o.overflow {
		return
	}
	var ok bool
	if o.buf, ok = growAppend(o.buf, p, o.max); !ok {
		o.buf, o.overflow = zeroed(o.buf), true
	}
}

func (o *nonstreamObserver) retained() int { return cap(o.buf) }

// Finish parses the teed body. A non-2xx body is an error envelope and
// yields no row (missing) without being parsed.
func (o *nonstreamObserver) Finish(status int, complete bool) Observation {
	defer func() { o.buf = zeroed(o.buf) }()
	switch {
	case o.overflow:
		return Observation{Outcome: ObservationOverflow}
	case !complete:
		return Observation{Outcome: ObservationMalformed}
	case !is2xx(status):
		return Observation{Outcome: ObservationMissing}
	}
	s := &jscan{b: o.buf}
	var usage usageFields
	found := false
	ok := s.object(0, func(key []byte, escaped bool) bool {
		if keyIs(key, escaped, "usage") {
			if found {
				return false
			}
			found = true
			var ok bool
			usage, ok = s.usageObject()
			return ok
		}
		return s.value(1)
	}) && s.end()
	switch {
	case !ok:
		return Observation{Outcome: ObservationMalformed}
	case !found:
		return Observation{Outcome: ObservationMissing}
	}
	return recorded(usage.vals, status)
}

// usageObject parses one usage object: any duplicate key, or a present
// counter that is not a non-negative int64 integer (null means absent), is
// malformed. Unknown members are validated and ignored.
func (s *jscan) usageObject() (usageFields, bool) {
	var u usageFields
	var keys []string
	ok := s.object(1, func(key []byte, escaped bool) bool {
		k := string(key)
		if escaped {
			var ok bool
			if k, ok = decodeKey(key); !ok {
				return false
			}
		}
		for _, seen := range keys {
			if seen == k {
				return false
			}
		}
		keys = append(keys, k)
		for i, name := range usageFieldNames {
			if k == name {
				if s.literal("null") {
					return true
				}
				v, ok := s.counter()
				u.vals[i], u.present[i] = v, ok
				return ok
			}
		}
		return s.value(2)
	})
	return u, ok
}

// counter accepts only a plain non-negative decimal integer within int64.
func (s *jscan) counter() (int64, bool) {
	s.ws()
	start, end, ok := s.number()
	if !ok {
		return 0, false
	}
	for _, c := range s.b[start:end] {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(string(s.b[start:end]), 10, 64)
	return v, err == nil
}

// ---- streaming SSE observer ----

type sseKind uint8

const (
	sseNone sseKind = iota
	sseOther
	sseStart
	sseDelta
	sseStop
	sseError
)

func classifySSE(name []byte) sseKind {
	switch string(name) {
	case "message_start":
		return sseStart
	case "message_delta":
		return sseDelta
	case "message_stop":
		return sseStop
	case "error":
		return sseError
	}
	return sseOther
}

// sseObserver incrementally parses relayed SSE with line, event and total
// limits. Usage fields are cumulative snapshots: the last value of each
// field wins, a decrease is malformed, omitted fields keep their value.
type sseObserver struct {
	lineMax, eventMax, totalMax int64
	total                       int64

	line    []byte
	data    []byte
	hasData bool
	kind    sseKind

	cur                         [usageFieldCount]int64
	seenUsage, started, stopped bool
	malformed, overflow         bool
}

func newSSEObserver(lineMax, eventMax, totalMax int64) *sseObserver {
	return &sseObserver{lineMax: lineMax, eventMax: eventMax, totalMax: totalMax}
}

func (o *sseObserver) detached() bool { return o.overflow || o.malformed }

func (o *sseObserver) setOverflow() {
	o.overflow = true
	o.line, o.data = zeroed(o.line), zeroed(o.data)
}

func (o *sseObserver) Write(p []byte) {
	if o.detached() {
		return
	}
	if o.total += int64(len(p)); o.total > o.totalMax {
		o.setOverflow()
		return
	}
	for len(p) > 0 && !o.detached() {
		idx := bytes.IndexByte(p, '\n')
		segment := p
		if idx >= 0 {
			segment = p[:idx]
		}
		var ok bool
		if o.line, ok = growAppend(o.line, segment, o.lineMax); !ok {
			o.setOverflow()
			return
		}
		if idx < 0 {
			return
		}
		o.processLine(bytes.TrimSuffix(o.line, []byte{'\r'}))
		if o.line != nil {
			clear(o.line)
			o.line = o.line[:0]
		}
		p = p[idx+1:]
	}
}

func (o *sseObserver) processLine(line []byte) {
	if len(line) == 0 {
		o.dispatch()
		return
	}
	if line[0] == ':' {
		return
	}
	field, value := line, []byte(nil)
	if i := bytes.IndexByte(line, ':'); i >= 0 {
		field, value = line[:i], line[i+1:]
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
	}
	switch string(field) {
	case "event":
		o.kind = classifySSE(value)
	case "data":
		var ok bool
		if o.hasData {
			if o.data, ok = growAppend(o.data, []byte{'\n'}, o.eventMax); !ok {
				o.setOverflow()
				return
			}
		}
		if o.data, ok = growAppend(o.data, value, o.eventMax); !ok {
			o.setOverflow()
			return
		}
		o.hasData = true
	}
}

func (o *sseObserver) dispatch() {
	kind, data, hasData := o.kind, o.data, o.hasData
	defer func() {
		if o.data != nil {
			clear(o.data)
			o.data = o.data[:0]
		}
		o.hasData, o.kind = false, sseNone
	}()
	if !hasData {
		return
	}
	switch kind {
	case sseNone, sseStart, sseDelta, sseStop:
	case sseError:
		o.malformed = true
		return
	default:
		return // unknown named event with valid framing: ignored unparsed
	}
	ev, ok := parseEventData(data)
	if kind == sseNone {
		if !ok {
			return // framing is valid; an untyped unparseable event is unknown
		}
		switch kind = ev.kind; kind {
		case sseStart, sseDelta, sseStop:
		case sseError:
			o.malformed = true
			return
		default:
			return
		}
	}
	if !ok || o.stopped {
		o.malformed = true
		return
	}
	switch kind {
	case sseStart:
		if o.started {
			o.malformed = true
			return
		}
		o.started = true
		o.apply(ev.messageUsage, ev.hasMessageUsage)
	case sseDelta:
		o.apply(ev.usage, ev.hasUsage)
	case sseStop:
		o.stopped = true
		if ev.hasUsage {
			for i := range ev.usage.present {
				if ev.usage.present[i] && ev.usage.vals[i] != o.cur[i] {
					o.malformed = true
				}
			}
		}
	}
}

func (o *sseObserver) apply(u usageFields, has bool) {
	if !has {
		return
	}
	for i := range u.present {
		if !u.present[i] {
			continue
		}
		if u.vals[i] < o.cur[i] {
			o.malformed = true
			return
		}
		o.cur[i] = u.vals[i]
		o.seenUsage = true
	}
}

func (o *sseObserver) Finish(status int, complete bool) Observation {
	defer func() { o.line, o.data = zeroed(o.line), zeroed(o.data) }()
	switch {
	case o.overflow:
		return Observation{Outcome: ObservationOverflow}
	case o.malformed, !complete, !is2xx(status), !o.stopped:
		return Observation{Outcome: ObservationMalformed}
	case !o.seenUsage:
		return Observation{Outcome: ObservationMissing}
	}
	return recorded(o.cur, status)
}

type sseEventData struct {
	kind                      sseKind
	usage, messageUsage       usageFields
	hasUsage, hasMessageUsage bool
}

// parseEventData parses one SSE data payload's root object for its type,
// root usage, and message.usage. Duplicate consumed keys are malformed.
func parseEventData(b []byte) (sseEventData, bool) {
	var ev sseEventData
	s := &jscan{b: b}
	seenType, seenMessage := false, false
	ok := s.object(0, func(key []byte, escaped bool) bool {
		switch {
		case keyIs(key, escaped, "type"):
			if seenType {
				return false
			}
			seenType = true
			s.ws()
			start, end, esc, ok := s.str()
			if ok && !esc {
				ev.kind = classifySSE(s.b[start:end])
			}
			return ok
		case keyIs(key, escaped, "usage"):
			if ev.hasUsage {
				return false
			}
			var ok bool
			ev.usage, ok = s.usageObject()
			ev.hasUsage = true
			return ok
		case keyIs(key, escaped, "message"):
			if seenMessage {
				return false
			}
			seenMessage = true
			return s.object(1, func(key []byte, escaped bool) bool {
				if keyIs(key, escaped, "usage") {
					if ev.hasMessageUsage {
						return false
					}
					var ok bool
					ev.messageUsage, ok = s.usageObject()
					ev.hasMessageUsage = true
					return ok
				}
				return s.value(2)
			})
		}
		return s.value(1)
	}) && s.end()
	return ev, ok
}
