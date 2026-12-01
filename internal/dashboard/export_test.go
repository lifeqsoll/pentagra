package dashboard

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"io"
	"strings"
	"testing"

	"penta/internal/storage"
)

func TestGraphExportsEscapeUntrustedLabelsAndKeepStructure(t *testing.T) {
	confidence := 0.85
	graph := storage.DashboardGraph{
		Nodes: []storage.DashboardNode{
			{ID: "host-1", Type: "host", Label: "<script>alert('x')</script>\nserver", Confidence: &confidence},
			{ID: "finding-1", Type: "finding", Label: "=HYPERLINK(\"https://example.invalid\")", Severity: "high"},
		},
		Edges: []storage.DashboardEdge{{ID: "edge-1", Source: "host-1", Target: "finding-1", Type: "EVIDENCED_BY", Confidence: &confidence}},
	}
	formats := []string{"json", "graphml", "csv", "mermaid", "dot"}
	for _, format := range formats {
		t.Run(format, func(t *testing.T) {
			data, contentType, extension, err := exportGraph(graph, format)
			if err != nil {
				t.Fatalf("exportGraph(): %v", err)
			}
			if len(data) == 0 || contentType == "" || extension == "" {
				t.Fatalf("export metadata/data is empty: %q %q %q", data, contentType, extension)
			}
			switch format {
			case "json":
				var decoded storage.DashboardGraph
				if err := json.Unmarshal(data, &decoded); err != nil || len(decoded.Nodes) != 2 || len(decoded.Edges) != 1 {
					t.Fatalf("JSON graph structure is invalid: %s (%v)", data, err)
				}
			case "graphml":
				var decoded graphMLDocument
				if err := xml.Unmarshal(data, &decoded); err != nil || len(decoded.Graph.Nodes) != 2 || len(decoded.Graph.Edges) != 1 {
					t.Fatalf("GraphML structure is invalid: %s (%v)", data, err)
				}
				if strings.Contains(string(data), "<script>") {
					t.Fatalf("GraphML label was not XML escaped: %s", data)
				}
			case "csv":
				if !strings.Contains(string(data), "'=") {
					t.Fatalf("CSV formula-looking data was not neutralized: %s", data)
				}
			case "mermaid":
				if strings.Count(string(data), "\n") > 4 || strings.Contains(string(data), "<script>") {
					t.Fatalf("Mermaid label escaped into diagram structure: %s", data)
				}
			case "dot":
				if strings.Count(string(data), "digraph") != 1 || strings.Count(string(data), "\n") != 7 {
					t.Fatalf("DOT output is malformed or unsafe: %s", data)
				}
			}
		})
	}
	if _, _, _, err := exportGraph(graph, "png"); err == nil {
		t.Fatal("unsupported export format was accepted")
	}
}

func TestNotesExportIncludesAttachmentsAndLinks(t *testing.T) {
	notes := []storage.DashboardNote{{
		ID:    "note-12345678",
		Title: "Database review",
		Attachments: []storage.DashboardAttachmentInfo{{
			ID:       "attachment-12345678",
			Filename: "evidence.txt",
			Content:  []byte("sanitized evidence"),
		}},
	}}
	archiveBytes, err := exportNotesZip(notes)
	if err != nil {
		t.Fatalf("exportNotesZip(): %v", err)
	}
	archive, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		t.Fatalf("open notes archive: %v", err)
	}
	files := make(map[string]string, len(archive.File))
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatalf("open %q: %v", file.Name, err)
		}
		content, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("read %q: read=%v close=%v", file.Name, readErr, closeErr)
		}
		files[file.Name] = string(content)
	}
	if files["attachments/database-review-note1234/attachment-12345678-evidence.txt"] != "sanitized evidence" {
		t.Fatalf("attachment was not included in archive: %#v", files)
	}
	if !strings.Contains(files["notes/database-review-note1234.md"], "../attachments/database-review-note1234/attachment-12345678-evidence.txt") {
		t.Fatalf("note does not link to its attachment: %q", files["notes/database-review-note1234.md"])
	}
}
