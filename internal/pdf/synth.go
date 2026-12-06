package pdf

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WriteSyntheticPDF writes a valid, minimal single-page native-text PDF using built-in
// Courier monospace font so `pdftotext -layout` extracts exact column alignment.
// Used for automated end-to-end tests and `spendbox demo` without external PDF libraries.
func WriteSyntheticPDF(path string, lines []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	var stream bytes.Buffer
	stream.WriteString("BT\n/F1 10 Tf\n36 756 Td\n14 TL\n")
	for i, line := range lines {
		escaped := escapePDFString(line)
		if i == 0 {
			fmt.Fprintf(&stream, "(%s) Tj\n", escaped)
		} else {
			fmt.Fprintf(&stream, "T* (%s) Tj\n", escaped)
		}
	}
	stream.WriteString("ET\n")

	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, 6)

	writeObj := func(id int, body string) {
		offsets[id] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", id, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>")
	writeObj(5, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", stream.Len(), stream.String()))

	xrefPos := out.Len()
	out.WriteString("xref\n0 6\n0000000000 65535 f \n")
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefPos)

	return os.WriteFile(path, out.Bytes(), 0o644)
}

func escapePDFString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "(", `\(`)
	s = strings.ReplaceAll(s, ")", `\)`)
	return s
}
