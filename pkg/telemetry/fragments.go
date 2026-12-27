package telemetry

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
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
	b, err := AssembleMetrics(parts, now)
	if err != nil {
		return Batch{}, err
	}
	if b == nil {
		return Batch{}, errors.New("invalid measurement size")
	}
	return *b, nil
}

func AssembleMetrics(parts []Batch, now time.Time) (*Batch, error) {
	if len(parts) == 0 || parts[0].Fragment == nil {
		return nil, errors.New("invalid measurement size")
	}
	first := parts[0].Fragment
	if first.Count < 2 || first.Count > MaxFragments || len(parts) > first.Count {
		return nil, errors.New("invalid measurement size")
	}
	b := parts[0]
	b.Samples, b.Events, b.Fragment = nil, nil, nil
	previous := -1
	for _, p := range parts {
		f := p.Fragment
		if f == nil || f.ID != first.ID || f.Count != first.Count || f.Index <= previous || f.Index >= first.Count ||
			p.Seq <= uint64(f.Index) || math.MaxUint64-p.Seq < uint64(f.Count-1-f.Index) ||
			p.Seq-uint64(f.Index) != b.Seq-uint64(first.Index) ||
			p.Generation != b.Generation || !p.At.Equal(b.At) || p.Stream != "metrics" {
			return nil, errors.New("inconsistent measurement fragments")
		}
		previous = f.Index
		b.Samples = append(b.Samples, p.Samples...)
		b.Events = append(b.Events, p.Events...)
	}
	b.Seq = parts[len(parts)-1].Seq
	if err := validate(b, now, len(parts)); err != nil {
		return nil, err
	}
	if len(parts) < first.Count {
		return nil, nil
	}
	return &b, nil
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
