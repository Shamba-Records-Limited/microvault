package recordpin

import "testing"

func TestNewRecord_HashesTheCanonicalBytes(t *testing.T) {
	r := NewRecord([]byte(`{"a":1}`), "loan")
	const expected = "015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"
	if r.SHA256 != expected || r.Tag != "loan" {
		t.Errorf("got %s %q", r.SHA256, r.Tag)
	}
}

func TestNewRecord_KeepsItsOwnCopy(t *testing.T) {
	in := []byte(`{"a":1}`)
	r := NewRecord(in, "")
	in[0] = 'X'
	if string(r.Bytes) != `{"a":1}` {
		t.Errorf("record changed with its input: %s", r.Bytes)
	}
}
