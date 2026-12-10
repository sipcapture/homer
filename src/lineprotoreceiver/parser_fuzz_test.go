package lineprotoreceiver

import "testing"

// Line protocol arrives on an HTTP endpoint from metric agents. The parser
// must take any bytes.
func FuzzParseLineProtocol(f *testing.F) {
	for _, seed := range []string{
		"cpu,host=a usage=0.5 1700000000000000000\n",
		"cpu,host=a,region=eu usage=1i,ok=true,name=\"x y\" 1700000000\n",
		"m v=1\nm v=2\n\n# comment\n",
		"m,t=a\\,b,k\\ 2=v f=\"q\\\"uote\",g=-1.5e10\n",
		"m f=\"unterminated\n",
		",=,= =\n",
		"m v=1 notatimestamp\n",
		"m\n",
		" \n\t\n",
		"m,=x v=1\nm,x= v=1\nm, v=1\nm v=\nm =1\n",
		"m v=9223372036854775808i 9223372036854775808\n",
		"m v=1u,w=-1u,x=tRuE,y=NaN,z=+Inf\n",
	} {
		f.Add([]byte(seed), "ns")
	}
	f.Add([]byte("m v=1 1700000000\n"), "s")
	f.Add([]byte("m v=1 1700000000000\n"), "ms")
	f.Add([]byte("m v=1 1700000000000000\n"), "us")
	f.Add([]byte("m v=1 1\n"), "bogus")

	f.Fuzz(func(t *testing.T, data []byte, precision string) {
		points, badLine, err := ParseLineProtocol(data, ParsePrecision(precision))
		if err != nil {
			if badLine < 0 {
				t.Fatalf("error %v without the index of the line it is in", err)
			}
			return
		}
		if badLine != -1 {
			t.Fatalf("no error and line index %d, want -1", badLine)
		}
		for _, p := range points {
			if p.Measurement == "" {
				t.Fatalf("point without a measurement from %q", data)
			}
		}
	})
}
