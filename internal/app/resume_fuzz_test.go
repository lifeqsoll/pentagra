package app

import (
	"encoding/json"
	"testing"

	"penta/internal/report"
	"penta/internal/scanner"
	"penta/internal/storage"
)

func FuzzDecodeStoredTaskResultIsBoundedAndDoesNotPanic(f *testing.F) {
	f.Add([]byte(`{"task_id":"task-fuzz","module_id":"module-fuzz","status":"partial"}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"task_id":`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			t.Skip()
		}
		stored := storage.StoredScanTask{TaskRecord: storage.TaskRecord{
			ID: "task-fuzz", ModuleID: "module-fuzz", Status: string(report.ExecutionPartial), ResultJSON: json.RawMessage(data),
		}}
		expected := scanner.Task{ID: "task-fuzz", ModuleID: "module-fuzz"}
		_, _, _ = decodeStoredTaskResult(stored, expected)
	})
}
