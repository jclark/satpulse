package lab

import (
	"bytes"
	"compress/gzip"
	"hash/crc32"
	"io"
	"reflect"
	"testing"
	"time"
)

func TestBlock(t *testing.T) {
	recs := [][]byte{
		bytes.Repeat([]byte("{\"chan\":\"a\",\"timestamp\":\"1.000000000\"}\n"), 500),
		[]byte("{\"sensor\":\"tcxo\",\"temp\":28.25}\n"),
		bytes.Repeat([]byte("{\"chan\":\"b\",\"timestamp\":\"2.000000000\"}\n"), 3),
	}
	all := bytes.Join(recs, nil)
	var blocks []*block
	for _, r := range recs {
		blocks = append(blocks, newBlock(r, time.Time{}))
	}
	if len(blocks[0].data) >= len(recs[0])/10 {
		t.Errorf("block of %d bytes compressed to %d", len(recs[0]), len(blocks[0].data))
	}
	gunzip := func(t *testing.T, data []byte, multistream bool) []byte {
		t.Helper()
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		gr.Multistream(multistream)
		got, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("gunzip: %v", err)
		}
		return got
	}
	t.Run("inflate", func(t *testing.T) {
		var got bytes.Buffer
		for _, b := range blocks {
			if err := b.inflate(&got); err != nil {
				t.Fatalf("inflate: %v", err)
			}
		}
		if !bytes.Equal(got.Bytes(), all) {
			t.Errorf("got  %q\nwant %q", got.Bytes(), all)
		}
	})
	t.Run("members joined into a file", func(t *testing.T) {
		var file []byte
		for _, b := range blocks {
			file = append(file, b.member()...)
		}
		if got := gunzip(t, file, true); !bytes.Equal(got, all) {
			t.Errorf("got  %q\nwant %q", got, all)
		}
	})
	t.Run("blocks joined into a single gzip stream", func(t *testing.T) {
		stream := bytes.Clone(gzipHeader)
		var crc uint32
		for _, b := range blocks {
			stream = append(stream, b.data...)
			crc = crc32Combine(crc, b.crc, b.size)
		}
		stream = append(stream, deflateFinal...)
		stream = appendGzipTrailer(stream, crc, uint32(len(all)))
		if got := gunzip(t, stream, false); !bytes.Equal(got, all) {
			t.Errorf("got  %q\nwant %q", got, all)
		}
	})
}

func TestCRC32Combine(t *testing.T) {
	data := make([]byte, 70000)
	for i := range data {
		data[i] = byte(i * 2654435761 >> 7)
	}
	tests := []struct {
		name  string
		split int
	}{
		{name: "empty first part", split: 0},
		{name: "one byte first", split: 1},
		{name: "one byte second", split: len(data) - 1},
		{name: "empty second part", split: len(data)},
		{name: "odd lengths", split: 12345},
		{name: "power of two second part", split: len(data) - 65536},
	}
	expect := crc32.ChecksumIEEE(data)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, b := data[:tc.split], data[tc.split:]
			if got := crc32Combine(crc32.ChecksumIEEE(a), crc32.ChecksumIEEE(b), len(b)); got != expect {
				t.Errorf("got %#x, want %#x", got, expect)
			}
		})
	}
}

func TestRecordStore(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	blockEnds := func(blocks []*block) []time.Time {
		var ends []time.Time
		for _, b := range blocks {
			ends = append(ends, b.end)
		}
		return ends
	}
	line := []byte("0123456789\n")
	// A block is three lines; history is 100 seconds.
	s := newRecordStore(3*len(line), 100*time.Second)
	_, _, ch, unsub := s.subscribe(-1, at(0))
	defer unsub()
	// Seven lines, one every ten seconds: blocks complete at 30 s and 60 s, and one line is left.
	var completed []*block
	for i := 1; i <= 7; i++ {
		if b := s.add(line, at(10*i)); b != nil {
			completed = append(completed, b)
			if b.size != 3*len(line) {
				t.Errorf("block has %d bytes of records, want %d", b.size, 3*len(line))
			}
		}
	}
	if got, expect := blockEnds(completed), []time.Time{at(30), at(60)}; !reflect.DeepEqual(got, expect) {
		t.Errorf("got  %v\nwant %v", got, expect)
	}
	for i := 1; i <= 7; i++ {
		if got := <-ch; !bytes.Equal(got, line) {
			t.Errorf("live line %d: got %q", i, got)
		}
	}
	tests := []struct {
		name         string
		maxAge       time.Duration
		expectBlocks []time.Time
		expectOpen   int
	}{
		{name: "all", maxAge: -1, expectBlocks: []time.Time{at(30), at(60)}, expectOpen: 1},
		{name: "none", maxAge: 0},
		{name: "last 20 seconds", maxAge: 20 * time.Second, expectBlocks: []time.Time{at(60)}, expectOpen: 1},
		{name: "last 5 seconds", maxAge: 5 * time.Second, expectOpen: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			blocks, open, _, unsub := s.subscribe(tc.maxAge, at(70))
			unsub()
			if got := blockEnds(blocks); !reflect.DeepEqual(got, tc.expectBlocks) {
				t.Errorf("got blocks %v\nwant %v", got, tc.expectBlocks)
			}
			if len(open) != tc.expectOpen*len(line) {
				t.Errorf("got %d bytes of the block being filled, want %d", len(open), tc.expectOpen*len(line))
			}
		})
	}
	// A block is dropped once it is older than the history, which is checked when a block completes.
	if b := s.finish(at(135)); b == nil || b.size != len(line) {
		t.Fatalf("finish: got %+v", b)
	}
	if b := s.finish(at(135)); b != nil {
		t.Errorf("finish with no records: got %+v", b)
	}
	blocks, _, _, unsub2 := s.subscribe(-1, at(135))
	unsub2()
	if got, expect := blockEnds(blocks), []time.Time{at(60), at(135)}; !reflect.DeepEqual(got, expect) {
		t.Errorf("after 135 s: got blocks %v\nwant %v", got, expect)
	}
}
