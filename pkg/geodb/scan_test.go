package geodb

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func message(field protowire.Number, fields ...[]byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, field, protowire.BytesType), bytes.Join(fields, nil))
}

func number(field protowire.Number, n uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, field, protowire.VarintType), n)
}

func entry(code string, records ...[]byte) []byte {
	return message(1, message(1, []byte(code)), bytes.Join(records, nil))
}

func domain(value string, attrs ...string) []byte {
	d := message(2, []byte(value))
	for _, k := range attrs {
		d = append(d, message(3, message(1, []byte(k)), number(2, 1))...)
	}
	return message(2, d)
}

func cidr(ip []byte, prefix uint64) []byte {
	return message(2, message(1, ip), number(2, prefix))
}

func scanData(t *testing.T, kind string, data []byte) Catalog {
	t.Helper()
	path := filepath.Join(t.TempDir(), "list.dat")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Scan(kind, path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var restored Catalog
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	return restored
}

func TestScanGeo(t *testing.T) {
	sites := scanData(t, "domain", bytes.Join([][]byte{
		entry("GOOGLE", domain("ads.example", "ads"), domain("cn.example", "cn")),
		entry("GEOLOCATION-!CN", domain("one.example", "cn", "ads"), domain("two.example", "ads", "cn"), domain("three.example")),
	}, nil))
	for selector, want := range map[string]bool{
		"google": true, "GOOGLE@CN": true, "google@ads": true, "google@ads@cn": false,
		"google@": false, "google@@cn": false, "!google": false, "missing": false,
		"geolocation-!cn@ads@cn": true, "geolocation-!cn@cn": true,
	} {
		if sites.Has(selector) != want {
			t.Errorf("Has(%q) want %v", selector, want)
		}
	}
	cat := sites.Categories["geolocation-!cn"]
	if cat.Count != 3 || cat.AttributeSets["ads@cn"] != 2 || cat.AttributeSets[""] != 1 {
		t.Errorf("unexpected counts after JSON round trip: %+v", cat)
	}
	ips := scanData(t, "ip", entry("RU", cidr([]byte{5, 0, 0, 0}, 8), cidr(make([]byte, 16), 128), message(2, message(1, make([]byte, 4)))))
	if !ips.Has("!ru") || !ips.Has("RU") || ips.Has("ru@cn") || !ips.Has("!!ru") || !ips.Has("!!!ru") || ips.Has("!!!") || ips.Categories["ru"].Count != 3 {
		t.Errorf("unexpected IP catalog: %+v", ips)
	}
}

func TestScanGeoRegex(t *testing.T) {
	valid := message(2, number(1, 1), message(2, []byte(`^example\.org$`)))
	sites := scanData(t, "domain", entry("RU", valid, domain("[")))
	if sites.Categories["ru"].Count != 2 {
		t.Fatal("expected a valid regex and a literal substring")
	}

	invalid := message(2, message(2, []byte("[")), number(1, 1))
	path := filepath.Join(t.TempDir(), "geosite.dat")
	if err := os.WriteFile(path, entry("RU", valid, invalid), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan("domain", path); err == nil {
		t.Fatal("accepted invalid regex with value before type")
	}
}
