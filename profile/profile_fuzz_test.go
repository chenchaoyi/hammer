package profile

import (
	"bytes"
	"math"
	"testing"
)

func FuzzLoadFromReader(f *testing.F) {
	seeds := [][]byte{
		[]byte(`[{"Name":"a","Weight":1,"Method":"GET","URL":"http://example.com"}]`),
		[]byte(`{"Weight":2,"Method":"POST","URL":"http://example.com/{{ uuid }}","Body":"{\"n\":{{ randInt 10 }}}","Type":"REST"}`),
		[]byte(`[{"Weight":1,"Method":"GET","URL":"http://example.com","ExpectStatus":[200,201],"ExpectJSON":{"ok":"true"}}]`),
		[]byte(`[]`),
		[]byte(`{invalid`),
		[]byte(`[{"Weight":0,"Method":"GET","URL":"http://example.com"}]`),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := LoadFromReader(bytes.NewReader(data))
		if err != nil {
			return
		}
		if len(p.Calls()) == 0 {
			t.Fatalf("LoadFromReader succeeded with 0 calls")
		}
		tw := float64(p.TotalWeight())
		if math.IsNaN(tw) || math.IsInf(tw, 0) || tw <= 0 {
			t.Fatalf("invalid TotalWeight %v", p.TotalWeight())
		}
		if c := p.NextCall(); c == nil {
			t.Fatalf("NextCall returned nil")
		}
	})
}

func FuzzLoadDataCSV(f *testing.F) {
	seeds := [][]byte{
		[]byte("id,name\n1,alice\n2,bob\n"),
		[]byte("a,b,c\n\"x,y\",z\n"),
		[]byte(""),
		[]byte("only_header\n"),
		[]byte(",\n1,2\n"),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		dp, err := LoadDataCSVFromReader(bytes.NewReader(data))
		if err != nil {
			return
		}
		if dp.Len() <= 0 {
			t.Fatalf("DataPool succeeded with Len=%d", dp.Len())
		}
		if row := dp.NextRow(); row == nil {
			t.Fatalf("DataPool.NextRow returned nil")
		}
	})
}
