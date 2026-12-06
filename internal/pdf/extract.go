package pdf

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"
)

// Extractor extracts layout-preserving text from native text PDFs via poppler-utils pdftotext.
type Extractor struct {
	BinPath string
}

// NewExtractor returns an Extractor using binPath (defaults to "pdftotext").
func NewExtractor(binPath string) *Extractor {
	if binPath == "" {
		binPath = "pdftotext"
	}
	return &Extractor{BinPath: binPath}
}

// ExtractLayout runs `pdftotext -layout <pdfPath> -` and returns the extracted UTF-8 text.
func (e *Extractor) ExtractLayout(ctx context.Context, pdfPath string) (string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, e.BinPath, "-layout", pdfPath, "-")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("pdftotext -layout %s: %w (%s)", pdfPath, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.String(), nil
}
