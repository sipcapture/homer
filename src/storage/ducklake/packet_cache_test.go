package ducklake

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/sipcapture/homer-core/src/decoder"
)

func cacheSize(c *packetValueCache) int {
	n := 0
	c.m.Range(func(_, _ any) bool { n++; return true })
	return n
}

// The capture node ID, the HEP version and the protocol type come from the
// packet, and anyone can send one. The caches keyed by them must not grow
// with the number of distinct values a sender makes up.
func TestPacketValueCachesAreBounded(t *testing.T) {
	const distinct = 3 * packetValueCacheMax

	for id := uint32(1_000_000); id < 1_000_000+distinct; id++ {
		if got, want := fastNodeID(id), strconv.FormatUint(uint64(id), 10); got != want {
			t.Fatalf("fastNodeID(%d) = %q", id, got)
		}
	}
	if n := cacheSize(&nodeIDCache); n > packetValueCacheMax {
		t.Errorf("node ID cache holds %d entries, limit %d", n, packetValueCacheMax)
	}

	for v := uint32(1_000_000); v < 1_000_000+distinct; v++ {
		if got, want := string(cachedSIPVersionOnlyJSON(v)), `{"version":`+strconv.FormatUint(uint64(v), 10)+`}`; got != want {
			t.Fatalf("cachedSIPVersionOnlyJSON(%d) = %s", v, got)
		}
	}
	if n := cacheSize(&sipVersionOnlyCache); n > packetValueCacheMax {
		t.Errorf("SIP version cache holds %d entries, limit %d", n, packetValueCacheMax)
	}

	for v := uint32(100); v < 100+distinct; v++ {
		hep := &decoder.HEP{Version: v, ProtoType: 100}
		var cell struct {
			Version   uint32 `json:"version"`
			ProtoType uint32 `json:"proto_type"`
		}
		if err := json.Unmarshal(buildSimpleExtraJSONCell(hep), &cell); err != nil {
			t.Fatal(err)
		}
		if cell.Version != v || cell.ProtoType != 100 {
			t.Fatalf("version %d: data_extra says version %d, proto_type %d", v, cell.Version, cell.ProtoType)
		}
	}
	if n := cacheSize(&simpleExtraCache); n > packetValueCacheMax {
		t.Errorf("data_extra cache holds %d entries, limit %d", n, packetValueCacheMax)
	}
}

// Two versions that differ above bit 15 shared a cache key, so the second
// packet was stored with the version of the first.
func TestDataExtraKeepsItsOwnVersion(t *testing.T) {
	for _, v := range []uint32{7, 7 + 1<<16, 7 + 1<<20} {
		got := string(buildSimpleExtraJSONCell(&decoder.HEP{Version: v, ProtoType: 99}))
		want := `{"version":` + strconv.FormatUint(uint64(v), 10) + `,"proto_type":99}`
		if got != want {
			t.Errorf("version %d: %s", v, got)
		}
	}
}
