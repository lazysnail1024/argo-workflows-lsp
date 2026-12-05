package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

type pinnedToolSpec struct {
	Name    string
	Version string
	URL     string
	SHA256  string
	Member  string // non-empty for .tar.gz, empty for single .gz
	RelOut  string
}

var pinnedOracleTools = []pinnedToolSpec{
	{
		Name:    "argo",
		Version: "3.6.0",
		URL:     "https://github.com/argoproj/argo-workflows/releases/download/v3.6.0/argo-linux-amd64.gz",
		SHA256:  "fa527acfeebc3a8c74a015883ff0ad97ac1114796389289eea631f5073a93343",
		Member:  "",
		RelOut:  "argo",
	},
	{
		Name:    "helm",
		Version: "3.19.0",
		URL:     "https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz",
		SHA256:  "a7f81ce08007091b86d8bd696eb4d86b8d0f2e1b9f6c714be62f82f96a594496",
		Member:  "linux-amd64/helm",
		RelOut:  "helm",
	},
	{
		Name:    "helm4",
		Version: "4.3.1",
		URL:     "https://get.helm.sh/helm-v4.3.1-linux-amd64.tar.gz",
		SHA256:  "0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b",
		Member:  "linux-amd64/helm",
		RelOut:  filepath.Join("helm4", "helm"),
	},
}

func cmdInstallTools(args []string) error {
	fs := flag.NewFlagSet("install-tools", flag.ContinueOnError)
	outputFlag := fs.String("output", "", "destination directory for pinned oracle tools")
	onlyFlag := fs.String("only", "all", "tool to install: all, argo, helm, or helm4")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outputFlag == "" {
		return fmt.Errorf("--output is required")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return fmt.Errorf("pinned oracle tools are only supported on linux/amd64")
	}
	var selected []pinnedToolSpec
	for _, spec := range pinnedOracleTools {
		if *onlyFlag == "all" || *onlyFlag == spec.Name {
			selected = append(selected, spec)
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("unknown --only value %q (expected all, argo, helm, or helm4)", *onlyFlag)
	}

	client := &http.Client{Timeout: 180 * time.Second}
	manifest := make([]map[string]any, 0, len(selected))

	for _, spec := range selected {
		resp, err := client.Get(spec.URL)
		if err != nil {
			return fmt.Errorf("downloading %s (%s): %w", spec.Name, spec.URL, err)
		}
		payload, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024*1024))
		resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("reading %s: %w", spec.Name, readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("downloading %s (%s): HTTP %d", spec.Name, spec.URL, resp.StatusCode)
		}
		if got := sha256Hex(payload); got != spec.SHA256 {
			return fmt.Errorf("%s download SHA-256 mismatch: got %s want %s", spec.Name, got, spec.SHA256)
		}

		var executable []byte
		if spec.Member != "" {
			gr, err := gzip.NewReader(bytes.NewReader(payload))
			if err != nil {
				return err
			}
			tr := tar.NewReader(gr)
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					gr.Close()
					return err
				}
				if hdr.Name == spec.Member {
					executable, err = io.ReadAll(io.LimitReader(tr, 256*1024*1024))
					if err != nil {
						gr.Close()
						return err
					}
					break
				}
			}
			gr.Close()
			if len(executable) == 0 {
				return fmt.Errorf("%s archive missing %s", spec.Name, spec.Member)
			}
		} else {
			gr, err := gzip.NewReader(bytes.NewReader(payload))
			if err != nil {
				return err
			}
			executable, err = io.ReadAll(io.LimitReader(gr, 256*1024*1024))
			gr.Close()
			if err != nil {
				return err
			}
		}

		target := filepath.Join(*outputFlag, spec.RelOut)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, executable, 0o755); err != nil {
			return err
		}
		_ = os.Chmod(target, 0o755)
		manifest = append(manifest, map[string]any{
			"tool":          spec.Name,
			"version":       spec.Version,
			"url":           spec.URL,
			"archiveSha256": spec.SHA256,
			"binarySha256":  sha256Hex(executable),
		})
	}

	encoded, err := canonicalPrettyJSON(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*outputFlag, "manifest.json"), encoded, 0o644); err != nil {
		return err
	}
	return nil
}
