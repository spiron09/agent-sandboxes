package docker

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func frame(stream byte, payload string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

func TestDemuxSplitsAndCaps(t *testing.T) {
	var in []byte
	in = append(in, frame(1, "hello ")...)
	in = append(in, frame(2, "warn")...)
	in = append(in, frame(1, "world, this is past the cap")...)
	in = append(in, frame(3, "ignored system frame")...)
	var res ExecResult
	if err := demux(bytes.NewReader(in), 11, &res); err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "hello world" || res.StdoutTruncated != 22 {
		t.Fatalf("stdout = %q truncated = %d", res.Stdout, res.StdoutTruncated)
	}
	if string(res.Stderr) != "warn" || res.StderrTruncated != 0 {
		t.Fatalf("stderr = %q truncated = %d", res.Stderr, res.StderrTruncated)
	}
}

func TestDemuxShortFrame(t *testing.T) {
	in := frame(1, "hello")[:10]
	var res ExecResult
	if err := demux(bytes.NewReader(in), 100, &res); err == nil {
		t.Fatal("want error on truncated frame")
	}
}
