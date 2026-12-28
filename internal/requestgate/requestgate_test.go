package requestgate

import (
	"context"
	"errors"
	"testing"
)

func TestRecordPOSTMarkerAttemptRequiresAndCallsRecorder(t *testing.T) {
	attempt := POSTMarkerAttempt{TaskID: "task-1", Method: "POST", URL: "https://app.example.test/comments", Parameter: "message", MarkerID: "marker-1"}
	if err := RecordPOSTMarkerAttempt(context.Background(), attempt); err == nil {
		t.Fatal("POST attempt without a recorder was accepted")
	}
	wantErr := errors.New("fixture persistence failure")
	calls := 0
	ctx := WithPOSTMarkerAttemptRecorder(context.Background(), func(_ context.Context, got POSTMarkerAttempt) error {
		calls++
		if got != attempt {
			t.Fatalf("recorded attempt = %#v; want %#v", got, attempt)
		}
		return wantErr
	})
	if err := RecordPOSTMarkerAttempt(ctx, attempt); !errors.Is(err, wantErr) || calls != 1 {
		t.Fatalf("RecordPOSTMarkerAttempt() = %v, calls=%d; want persistence error and one call", err, calls)
	}
}
