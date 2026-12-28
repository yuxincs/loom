// Package vector defines Loom's embedding identity and storage representation.
package vector

import (
	"encoding/binary"
	"math"
)

// Model identifies a vector space, including the passage prefix and normalization.
type Model struct {
	ID         string `json:"model_id"`
	Dimensions int    `json:"dimensions"`
}

// Value keeps each packed embedding paired with the model that produced it.
type Value struct {
	ID   string
	Data []byte
}

// Matches checks the model identity and encoded width before vector reuse.
func (m Model) Matches(v Value) bool {
	return m.ID == v.ID && len(v.Data) == 4*m.Dimensions
}

// Pack encodes float32 coordinates in the SQLite chunk format.
func Pack(id string, values []float32) Value {
	data := make([]byte, len(values)*4)
	for i, v := range values {
		binary.LittleEndian.PutUint32(data[4*i:], math.Float32bits(v))
	}
	return Value{ID: id, Data: data}
}

// Cosine compares two packed vectors. Invalid or zero-norm values have no score.
func Cosine(a, b []byte) (float64, bool) {
	if len(a) == 0 || len(a) != len(b) || len(a)%4 != 0 {
		return 0, false
	}
	var xx, xy, yy float64
	for i := 0; i < len(a); i += 4 {
		x := float64(math.Float32frombits(binary.LittleEndian.Uint32(a[i:])))
		y := float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i:])))
		xx += x * x
		yy += y * y
		xy += x * y
	}
	score := xy / math.Sqrt(xx*yy)
	return score, !math.IsNaN(score) && !math.IsInf(score, 0)
}
