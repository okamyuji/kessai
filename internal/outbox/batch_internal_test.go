package outbox

import "testing"

func TestBatchSize_defaults_non_positive_to_ten_and_caps_at_thousand(t *testing.T) {
	for in, want := range map[int32]int32{-1: 10, 0: 10, 1: 1, 5: 5, 1000: 1000, 1001: 1000} {
		if got := (&Relay{Batch: in}).batchSize(); got != want {
			t.Errorf("Batch=%d: got %d want %d", in, got, want)
		}
	}
}
