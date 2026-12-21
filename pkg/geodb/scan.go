package geodb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	maxFile           = 200 << 20
	maxEntry          = 100 << 20
	maxCategories     = 8192
	maxAttributes     = 16
	maxAttributeBytes = 64
	maxCategorySets   = 512
	maxCatalogSets    = 32768
	maxCatalogBytes   = 4 << 20
	maxRegexBytes     = 16 << 10
)

type catalogBudget struct {
	bytes, sets int
}

type Catalog struct {
	Kind       string              `json:"kind"`
	Categories map[string]Category `json:"categories"`
}

type Category struct {
	Count         int            `json:"count"`
	AttributeSets map[string]int `json:"attribute_sets,omitempty"`
}

func (c Catalog) Has(selector string) bool {
	code, attrs, filtered := strings.Cut(strings.ToLower(selector), "@")
	if c.Kind == "ip" {
		code = strings.TrimLeft(code, "!")
	} else if strings.HasPrefix(code, "!") {
		return false
	}
	category := c.Categories[code]
	if !filtered {
		return category.Count > 0
	}
	if c.Kind != "domain" {
		return false
	}
	want := strings.Split(attrs, "@")
	if slices.Contains(want, "") {
		return false
	}
sets:
	for key, count := range category.AttributeSets {
		have := strings.Split(key, "@")
		for _, attr := range want {
			if !slices.Contains(have, attr) {
				continue sets
			}
		}
		if count > 0 {
			return true
		}
	}
	return false
}

func Scan(kind, path string) (Catalog, error) {
	return scan(context.Background(), kind, path)
}

func scan(ctx context.Context, kind, path string) (Catalog, error) {
	bad := errors.New("the file is not a geosite list")
	switch kind {
	case "ip":
		bad = errors.New("the file is not a geoip list")
	case "domain":
	default:
		return Catalog{}, errors.New("unknown geo kind")
	}
	f, err := os.Open(path)
	if err != nil {
		return Catalog{}, err
	}
	defer f.Close()
	limited := &io.LimitedReader{R: f, N: maxFile + 1}
	r := bufio.NewReaderSize(limited, 64<<10)
	c := Catalog{Kind: kind, Categories: make(map[string]Category)}
	budget := catalogBudget{bytes: 64}
	var buf []byte
	for {
		tag, err := r.ReadByte()
		if err == io.EOF {
			break
		}
		if err != nil || tag != 0x0a || len(c.Categories) >= maxCategories {
			return Catalog{}, bad
		}
		n, err := binary.ReadUvarint(r)
		if err != nil || n == 0 {
			return Catalog{}, bad
		}
		if n > maxEntry || n >= uint64(limited.N+int64(r.Buffered())) {
			return Catalog{}, fmt.Errorf("geo file or entry too big (limits %d and %d bytes)", maxFile, maxEntry)
		}
		if uint64(cap(buf)) < n {
			buf = make([]byte, n)
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return Catalog{}, bad
		}
		code, category, ok := budget.scanEntry(ctx, kind, buf[:n])
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		if _, duplicate := c.Categories[code]; !ok || duplicate {
			return Catalog{}, bad
		}
		c.Categories[code] = category
	}
	if len(c.Categories) == 0 {
		return Catalog{}, bad
	}
	return c, nil
}

type field struct {
	num protowire.Number
	typ protowire.Type
	b   []byte
	v   uint64
}

func next(buf *[]byte) field {
	num, typ, n := protowire.ConsumeTag(*buf)
	if n < 0 || !num.IsValid() {
		return field{}
	}
	f := field{num: num, typ: typ}
	data := (*buf)[n:]
	switch typ {
	case protowire.BytesType:
		f.b, n = protowire.ConsumeBytes(data)
	case protowire.VarintType:
		f.v, n = protowire.ConsumeVarint(data)
	default:
		return field{}
	}
	if n < 0 {
		return field{}
	}
	*buf = data[n:]
	return f
}

func (f field) text() bool {
	return len(bytes.TrimSpace(f.b)) > 0 && utf8.Valid(f.b) && !bytes.ContainsRune(f.b, 0)
}

func (budget *catalogBudget) scanEntry(ctx context.Context, kind string, buf []byte) (string, Category, bool) {
	if len(buf) < 2 || buf[0] != 0x0a || buf[1] > 127 || int(buf[1]) > len(buf)-2 {
		return "", Category{}, false
	}
	raw := buf[2 : 2+int(buf[1])]
	if !(field{b: raw}).text() {
		return "", Category{}, false
	}
	code := strings.ToLower(string(raw))
	budget.bytes += 128 + 6*len(code)
	if budget.bytes > maxCatalogBytes || strings.ToUpper(code) != string(raw) {
		return "", Category{}, false
	}
	buf = buf[2+len(raw):]
	var cat Category
	if kind == "domain" {
		cat.AttributeSets = make(map[string]int)
	}
	for len(buf) > 0 {
		f := next(&buf)
		if kind == "ip" && f.num == 3 && f.typ == protowire.VarintType {
			continue
		}
		if f.num != 2 || f.typ != protowire.BytesType || ctx.Err() != nil {
			return "", Category{}, false
		}
		if kind == "domain" {
			attrs, ok := scanDomain(f.b)
			if !ok {
				return "", Category{}, false
			}
			if cat.AttributeSets[attrs] == 0 {
				budget.sets++
				budget.bytes += 32 + 6*len(attrs)
				if len(cat.AttributeSets) >= maxCategorySets || budget.sets > maxCatalogSets || budget.bytes > maxCatalogBytes {
					return "", Category{}, false
				}
			}
			cat.AttributeSets[attrs]++
		} else if !validCIDR(f.b) {
			return "", Category{}, false
		}
		cat.Count++
	}
	return code, cat, cat.Count > 0
}

func validCIDR(buf []byte) bool {
	var size int
	var prefix uint64
	for len(buf) > 0 {
		f := next(&buf)
		switch {
		case f.num == 1 && (len(f.b) == 4 || len(f.b) == 16):
			size = len(f.b)
		case f.num == 2 && f.typ == protowire.VarintType:
			prefix = f.v
		default:
			return false
		}
	}
	return size != 0 && prefix <= uint64(size*8)
}

func scanDomain(buf []byte) (string, bool) {
	var typ uint64
	var value []byte
	var attrs []string
	for len(buf) > 0 {
		f := next(&buf)
		switch {
		case f.num == 1 && f.typ == protowire.VarintType && f.v <= 3:
			typ = f.v
		case f.num == 2 && f.text():
			value = f.b
		case f.num == 3 && f.typ == protowire.BytesType && len(attrs) < maxAttributes:
			key := attributeKey(f.b)
			if key == "" {
				return "", false
			}
			attrs = append(attrs, key)
		default:
			return "", false
		}
	}
	if typ == 1 {
		if len(value) > maxRegexBytes {
			return "", false
		}
		if _, err := regexp.Compile(string(value)); err != nil {
			return "", false
		}
	}
	slices.Sort(attrs)
	return strings.Join(slices.Compact(attrs), "@"), len(value) != 0
}

func attributeKey(buf []byte) string {
	var key string
	for len(buf) > 0 {
		f := next(&buf)
		switch {
		case f.num == 1 && len(f.b) <= maxAttributeBytes && f.text() && !bytes.ContainsRune(f.b, '@'):
			key = string(f.b)
		case (f.num == 2 || f.num == 3) && f.typ == protowire.VarintType:
		default:
			return ""
		}
	}
	return key
}
