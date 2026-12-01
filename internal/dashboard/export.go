package dashboard

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"penta/internal/storage"
)

func exportGraph(graph storage.DashboardGraph, format string) ([]byte, string, string, error) {
	switch format {
	case "json":
		data, err := json.MarshalIndent(graph, "", "  ")
		return append(data, '\n'), "application/json; charset=utf-8", "json", err
	case "graphml":
		data, err := graphML(graph)
		return data, "application/graphml+xml; charset=utf-8", "graphml", err
	case "csv":
		data, err := graphCSV(graph)
		return data, "text/csv; charset=utf-8", "csv", err
	case "mermaid":
		return mermaidGraph(graph), "text/plain; charset=utf-8", "mmd", nil
	case "dot":
		return dotGraph(graph), "text/vnd.graphviz; charset=utf-8", "dot", nil
	default:
		return nil, "", "", fmt.Errorf("unsupported graph export format %q", format)
	}
}

func exportNotesZip(notes []storage.DashboardNote) ([]byte, error) {
	var output bytes.Buffer
	archive := zip.NewWriter(&output)
	readme, err := archive.Create("README.md")
	if err != nil {
		return nil, fmt.Errorf("create archive readme: %w", err)
	}
	if _, err := readme.Write([]byte("# PENTAGRA Notes Export\n\nThis archive contains Markdown notes exported from the local PENTAGRA workspace. Internal `[[links]]` are preserved for Obsidian-compatible vaults.\n")); err != nil {
		return nil, fmt.Errorf("write archive readme: %w", err)
	}
	for _, note := range notes {
		noteFilename := noteMarkdownFilename(note)
		filename := "notes/" + noteFilename + ".md"
		writer, err := archive.Create(filename)
		if err != nil {
			return nil, fmt.Errorf("create note archive entry: %w", err)
		}
		content := note.Content
		if !strings.HasPrefix(content, "---\n") {
			var frontmatter strings.Builder
			frontmatter.WriteString("---\ntitle: ")
			frontmatter.WriteString(strconv.Quote(note.Title))
			frontmatter.WriteString("\ntags:\n")
			for _, tag := range note.Tags {
				frontmatter.WriteString("  - ")
				frontmatter.WriteString(strconv.Quote(tag))
				frontmatter.WriteByte('\n')
			}
			frontmatter.WriteString("---\n\n")
			content = frontmatter.String() + content
		}
		if len(note.Attachments) > 0 {
			content += "\n\n## Attachments\n\n"
			for _, attachment := range note.Attachments {
				attachmentFilename := noteAttachmentArchiveFilename(attachment)
				content += "- [" + escapeMarkdownLinkLabel(attachment.Filename) + "](../attachments/" + noteFilename + "/" + url.PathEscape(attachmentFilename) + ")\n"
			}
		}
		if _, err := writer.Write([]byte(content)); err != nil {
			return nil, fmt.Errorf("write note archive entry: %w", err)
		}
		for _, attachment := range note.Attachments {
			attachmentFilename := noteAttachmentArchiveFilename(attachment)
			entry, err := archive.Create("attachments/" + noteFilename + "/" + attachmentFilename)
			if err != nil {
				return nil, fmt.Errorf("create attachment archive entry: %w", err)
			}
			if _, err := entry.Write(attachment.Content); err != nil {
				return nil, fmt.Errorf("write attachment archive entry: %w", err)
			}
		}
	}
	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("finish notes archive: %w", err)
	}
	return output.Bytes(), nil
}

func noteAttachmentArchiveFilename(attachment storage.DashboardAttachmentInfo) string {
	id := safeArchiveComponent(attachment.ID, 32)
	name := safeArchiveComponent(attachment.Filename, 180)
	return id + "-" + name
}

func safeArchiveComponent(value string, limit int) string {
	var result strings.Builder
	for _, char := range value {
		if !(unicode.IsLetter(char) || unicode.IsNumber(char) || strings.ContainsRune(" ._-", char)) {
			char = '-'
		}
		if result.Len()+len(string(char)) > limit {
			break
		}
		result.WriteRune(char)
	}
	cleaned := strings.Trim(result.String(), " .-")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "attachment"
	}
	return cleaned
}

func escapeMarkdownLinkLabel(value string) string {
	return strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]").Replace(value)
}

func noteMarkdownFilename(note storage.DashboardNote) string {
	var slug strings.Builder
	lastDash := false
	for _, char := range strings.ToLower(note.Title) {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' {
			slug.WriteRune(char)
			lastDash = false
		} else if !lastDash && slug.Len() > 0 {
			slug.WriteByte('-')
			lastDash = true
		}
		if slug.Len() >= 60 {
			break
		}
	}
	name := strings.Trim(slug.String(), "-")
	if name == "" {
		name = "note"
	}
	identifier := strings.ReplaceAll(note.ID, "-", "")
	if len(identifier) > 8 {
		identifier = identifier[:8]
	}
	for _, char := range identifier {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9') {
			identifier = "note"
			break
		}
	}
	return name + "-" + identifier
}

type graphMLDocument struct {
	XMLName xml.Name       `xml:"graphml"`
	XMLNS   string         `xml:"xmlns,attr"`
	Keys    []graphMLKey   `xml:"key"`
	Graph   graphMLNetwork `xml:"graph"`
}

type graphMLKey struct {
	ID       string `xml:"id,attr"`
	For      string `xml:"for,attr"`
	Name     string `xml:"attr.name,attr"`
	DataType string `xml:"attr.type,attr"`
}

type graphMLNetwork struct {
	ID          string        `xml:"id,attr"`
	EdgeDefault string        `xml:"edgedefault,attr"`
	Nodes       []graphMLNode `xml:"node"`
	Edges       []graphMLEdge `xml:"edge"`
}

type graphMLNode struct {
	ID   string        `xml:"id,attr"`
	Data []graphMLData `xml:"data"`
}

type graphMLEdge struct {
	ID     string        `xml:"id,attr"`
	Source string        `xml:"source,attr"`
	Target string        `xml:"target,attr"`
	Data   []graphMLData `xml:"data"`
}

type graphMLData struct {
	Key   string `xml:"key,attr"`
	Value string `xml:",chardata"`
}

func graphML(graph storage.DashboardGraph) ([]byte, error) {
	document := graphMLDocument{
		XMLNS: "http://graphml.graphdrawing.org/xmlns",
		Keys: []graphMLKey{
			{ID: "label", For: "node", Name: "label", DataType: "string"},
			{ID: "type", For: "node", Name: "type", DataType: "string"},
			{ID: "confidence", For: "node", Name: "confidence", DataType: "double"},
			{ID: "severity", For: "node", Name: "severity", DataType: "string"},
			{ID: "relation", For: "edge", Name: "relation", DataType: "string"},
			{ID: "edge_confidence", For: "edge", Name: "confidence", DataType: "double"},
		},
		Graph: graphMLNetwork{ID: "PENTAGRA", EdgeDefault: "directed"},
	}
	for _, node := range graph.Nodes {
		data := []graphMLData{{Key: "label", Value: node.Label}, {Key: "type", Value: node.Type}}
		if node.Confidence != nil {
			data = append(data, graphMLData{Key: "confidence", Value: strconv.FormatFloat(*node.Confidence, 'f', -1, 64)})
		}
		if node.Severity != "" {
			data = append(data, graphMLData{Key: "severity", Value: node.Severity})
		}
		document.Graph.Nodes = append(document.Graph.Nodes, graphMLNode{ID: node.ID, Data: data})
	}
	for _, edge := range graph.Edges {
		data := []graphMLData{{Key: "relation", Value: edge.Type}}
		if edge.Confidence != nil {
			data = append(data, graphMLData{Key: "edge_confidence", Value: strconv.FormatFloat(*edge.Confidence, 'f', -1, 64)})
		}
		document.Graph.Edges = append(document.Graph.Edges, graphMLEdge{ID: edge.ID, Source: edge.Source, Target: edge.Target, Data: data})
	}
	var output bytes.Buffer
	output.WriteString(xml.Header)
	encoder := xml.NewEncoder(&output)
	encoder.Indent("", "  ")
	if err := encoder.Encode(document); err != nil {
		return nil, fmt.Errorf("encode GraphML: %w", err)
	}
	output.WriteByte('\n')
	return output.Bytes(), nil
}

func graphCSV(graph storage.DashboardGraph) ([]byte, error) {
	var output bytes.Buffer
	writer := csv.NewWriter(&output)
	if err := writer.Write([]string{"record_type", "id", "label", "node_type", "source", "target", "relation", "confidence", "severity", "source_tool"}); err != nil {
		return nil, err
	}
	for _, node := range graph.Nodes {
		confidence := ""
		if node.Confidence != nil {
			confidence = strconv.FormatFloat(*node.Confidence, 'f', -1, 64)
		}
		row := []string{"node", node.ID, node.Label, node.Type, "", "", "", confidence, node.Severity, node.SourceTool}
		for index := range row {
			row[index] = safeCSVCell(row[index])
		}
		if err := writer.Write(row); err != nil {
			return nil, err
		}
	}
	for _, edge := range graph.Edges {
		confidence := ""
		if edge.Confidence != nil {
			confidence = strconv.FormatFloat(*edge.Confidence, 'f', -1, 64)
		}
		row := []string{"edge", edge.ID, "", "", edge.Source, edge.Target, edge.Type, confidence, "", ""}
		for index := range row {
			row[index] = safeCSVCell(row[index])
		}
		if err := writer.Write(row); err != nil {
			return nil, err
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func safeCSVCell(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

func mermaidGraph(graph storage.DashboardGraph) []byte {
	var output strings.Builder
	output.WriteString("flowchart LR\n")
	ids := make(map[string]string, len(graph.Nodes))
	for _, node := range graph.Nodes {
		id := exportNodeID(node.ID)
		ids[node.ID] = id
		fmt.Fprintf(&output, "  %s[%s]\n", id, mermaidLabel(node.Label+" · "+node.Type))
	}
	for _, edge := range graph.Edges {
		from, fromOK := ids[edge.Source]
		to, toOK := ids[edge.Target]
		if !fromOK || !toOK {
			continue
		}
		fmt.Fprintf(&output, "  %s -->|%s| %s\n", from, mermaidLabel(edge.Type), to)
	}
	return []byte(output.String())
}

func mermaidLabel(value string) string {
	replacer := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ", "|", "/", "[", "(", "]", ")", "{", "(", "}", ")", "\"", "'", "<", "&lt;", ">", "&gt;")
	return "\"" + replacer.Replace(value) + "\""
}

func dotGraph(graph storage.DashboardGraph) []byte {
	var output strings.Builder
	output.WriteString("digraph PENTAGRA {\n  rankdir=LR;\n  graph [bgcolor=\"transparent\"];\n")
	ids := make(map[string]string, len(graph.Nodes))
	for _, node := range graph.Nodes {
		id := exportNodeID(node.ID)
		ids[node.ID] = id
		label := node.Label + "\\n" + node.Type
		fmt.Fprintf(&output, "  %s [label=%s];\n", id, strconv.Quote(label))
	}
	for _, edge := range graph.Edges {
		from, fromOK := ids[edge.Source]
		to, toOK := ids[edge.Target]
		if !fromOK || !toOK {
			continue
		}
		fmt.Fprintf(&output, "  %s -> %s [label=%s];\n", from, to, strconv.Quote(edge.Type))
	}
	output.WriteString("}\n")
	return []byte(output.String())
}

func exportNodeID(value string) string {
	hash := sha256.Sum256([]byte(value))
	return "n" + fmt.Sprintf("%x", hash[:8])
}
