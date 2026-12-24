package dashcam

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"reflect"
	"testing"
)

func TestSlotsAfter(t *testing.T) {
	for _, c := range []struct {
		last, lo, hi int16
		want         []int16
	}{
		{0, 1, 4, []int16{1, 2, 3, 4}},
		{2, 1, 4, []int16{3, 4, 1, 2}},
		{4, 1, 4, []int16{1, 2, 3, 4}},
		{0, 35, 35, []int16{35}},
		{35, 35, 35, []int16{35}},
	} {
		if got := slotsAfter(c.last, c.lo, c.hi); !reflect.DeepEqual(got, c.want) {
			t.Errorf("after %d in %d-%d: %v, want %v", c.last, c.lo, c.hi, got, c.want)
		}
	}
}

func TestVoiceTarHoldsOneFileNamedForTheSlot(t *testing.T) {
	pcm := []byte{1, 2, 3, 4}
	b, err := voiceTar(7, pcm)
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(bytes.NewReader(b))
	h, err := r.Next()
	if err != nil || h.Name != "007.pcm" {
		t.Fatalf("file %+v, %v", h, err)
	}
	if got, _ := io.ReadAll(r); !bytes.Equal(got, pcm) {
		t.Errorf("sound %v", got)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("a second file: %v", err)
	}
}
