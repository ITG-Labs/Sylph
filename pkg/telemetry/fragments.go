package telemetry

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strconv"
	"time"
)

type Fragment struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
	Count int    `json:"count"`
}

func SplitMetrics(b Batch) []Batch {
	count := max((len(b.Samples)+MaxSamples-1)/MaxSamples, (len(b.Events)+MaxRecords-1)/MaxRecords)
	if count <= 1 {
		return []Batch{b}
	}
	id := rand.Text()
	parts := make([]Batch, count)
	for i := range parts {
		ns, ne := min(len(b.Samples), MaxSamples), min(len(b.Events), MaxRecords)
		p := b
		p.ID = id + "-" + strconv.Itoa(i)
		p.Fragment = &Fragment{id, i, count}
		p.Samples, p.Events = b.Samples[:ns:ns], b.Events[:ne:ne]
		parts[i] = p
		b.Samples, b.Events = b.Samples[ns:], b.Events[ne:]
		b.Seq++
	}
	return parts
}

func JoinMetrics(parts []Batch, now time.Time) (Batch, error) {
	if len(parts) < 2 || len(parts) > MaxFragments || parts[0].Fragment == nil {
		return Batch{}, errors.New("invalid measurement size")
	}
	b := parts[0]
	b.Samples, b.Events, b.Fragment = nil, nil, nil
	for i, p := range parts {
		f := p.Fragment
		if f == nil || f.ID != parts[0].Fragment.ID || f.Count != len(parts) || f.Index != i ||
			p.Seq != b.Seq+uint64(i) || p.Generation != b.Generation || !p.At.Equal(b.At) || p.Stream != "metrics" {
			return Batch{}, errors.New("inconsistent measurement fragments")
		}
		b.Samples = append(b.Samples, p.Samples...)
		b.Events = append(b.Events, p.Events...)
	}
	b.Seq = parts[len(parts)-1].Seq
	return b, validate(b, now, len(parts))
}

func EncodeBatch(b Batch, now time.Time) ([]byte, error) {
	if err := Validate(b, now); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(b)
	if err != nil || len(raw) > MaxDecoded {
		return nil, errors.New("invalid batch size")
	}
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	if _, err := z.Write(raw); err != nil {
		return nil, err
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > MaxCompressed {
		return nil, errors.New("compressed batch too large")
	}
	return buf.Bytes(), nil
}
