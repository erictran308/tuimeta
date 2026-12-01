// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/erictran308/tuimeta/helper/internal/hlog"
	"github.com/erictran308/tuimeta/helper/internal/proto"
)

// written is every line a writer wrote to out, once it's closed.
func written(t *testing.T, out *bytes.Buffer) []string {
	t.Helper()
	var lines []string
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}

// pieces reads its chunks one per Read (as much as fits), and once
// they're all read, with check, makes sure nothing of them is left in the
// buffer read into.
type pieces struct {
	t      *testing.T
	chunks []string
	check  bool
	full   []byte
}

func (p *pieces) Read(b []byte) (int, error) {
	if p.full == nil {
		p.full = b[:cap(b)]
	}
	if len(p.chunks) == 0 {
		if i := bytes.IndexFunc(p.full, func(r rune) bool { return r != 0 }); p.check && i >= 0 {
			p.t.Errorf("left in the buffer: %q", bytes.Trim(p.full, "\x00"))
		}
		return 0, io.EOF
	}
	n := copy(b, p.chunks[0])
	if p.chunks[0] = p.chunks[0][n:]; p.chunks[0] == "" {
		p.chunks = p.chunks[1:]
	}
	return n, nil
}

func TestARequestReadLeavesNothingOfItBehind(t *testing.T) {
	// The PIN's line starts in the read that ends the line before it.
	r := &pieces{t: t, check: true, chunks: []string{"{\"typing\":1}\n{\"pin\":\"12", "3456\"}\n"}}
	var got []string
	if err := readLines(r, 1<<20, func(l []byte) { got = append(got, string(l)) }, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != `{"pin":"123456"}` {
		t.Errorf("lines %q", got)
	}
	// A line longer than the buffer, read in pieces, and the last one
	// without its end.
	long := strings.Repeat("x", 100<<10)
	r = &pieces{t: t, chunks: []string{long[:70<<10], long[70<<10:] + "\nlast"}}
	got = nil
	if err := readLines(r, 1<<20, func(l []byte) { got = append(got, string(l)) }, func() {}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != long || got[1] != "last" {
		t.Errorf("%d lines", len(got))
	}
}

func TestNoLineWrittenIsLongerThanTuimetaReads(t *testing.T) {
	logBuf := &syncBuffer{}
	hlog.SetOutput(logBuf)
	var out bytes.Buffer
	wr := newWriter(&out, proto.NewHello("test"), nil)
	// {"id":N,"result":"…"} and its newline: 21 bytes around the text.
	id := func(n uint64) *uint64 { return &n }
	wr.send(response{ID: id(1), Result: strings.Repeat("a", MaxOutLine-21)})
	wr.send(response{ID: id(2), Result: strings.Repeat("a", MaxOutLine-20)})
	wr.send(proto.MessageEvent{Event: "message", Message: proto.Message{ID: 1, Text: strings.Repeat("<", MaxOutLine/6)}})
	wr.send(response{ID: id(3), Result: "after"})
	wr.close(5 * time.Second)

	lines := written(t, &out)
	if len(lines) != 4 {
		t.Fatalf("%d lines", len(lines))
	}
	for i, l := range lines {
		if len(l)+1 > MaxOutLine {
			t.Errorf("line %d is %d bytes", i, len(l)+1)
		}
	}
	if len(lines[1])+1 != MaxOutLine {
		t.Errorf("a line of exactly the limit became %d bytes", len(lines[1])+1)
	}
	var over response
	if err := json.Unmarshal([]byte(lines[2]), &over); err != nil || over.ID == nil || *over.ID != 2 || over.Error == nil || over.Error.Code != proto.Internal {
		t.Errorf("the answer over the limit became %.200s", lines[2])
	}
	if !strings.Contains(lines[3], `"result":"after"`) {
		t.Errorf("then %.200s", lines[3])
	}
	if log := logBuf.String(); !strings.Contains(log, "dropped an event too long") || strings.Contains(log, "<<<") {
		t.Errorf("the log: %.300s", log)
	}
}
