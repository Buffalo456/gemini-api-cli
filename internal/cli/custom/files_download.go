// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package custom

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/google-gemini/gemini-api-cli/internal/interactive"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/sdkerrors"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const maxFileDownloadRedirects = 3

// newFilesDownloadCmd builds the "files download" command. Downloading raw
// bytes via /download/<version>/files/<id>:download?alt=media is absent from
// the OpenAPI spec, so it is hand-written over rawTransport just like
// "files upload" and "environments files download".
func newFilesDownloadCmd() *cobra.Command {
	var (
		fileFlag string
		outFlag  string
	)

	cmd := &cobra.Command{
		Use:   "download <file>",
		Short: "Download a generated file's raw bytes from the Files API",
		Long: "Download a file's raw bytes from the Files API and write them to disk (or stdout\n" +
			"with --out -). Pass either files/<id> or the bare <id>.\n\n" +
			"The output path defaults to ./<id>[.<ext>]; when --out names an existing\n" +
			"directory (or ends with a path separator), the file is written inside it.\n" +
			"By default, stdout prints the written local path (or a structured envelope\n" +
			"with -o json).\n\n" +
			"Arguments:\n  <file>  File resource name (files/<id> or bare <id>)",
		Example: "  gemini-api files download files/abc123\n" +
			"  gemini-api files download abc123 --out ./downloads/\n" +
			"  gemini-api files download files/abc123 --out ./output.mp4",
		Args: func(cmd *cobra.Command, args []string) error {
			if usage.UsageRequested(cmd) {
				return nil
			}
			if len(args) > 1 {
				return usageError(fmt.Sprintf("accepts 1 argument (<file>), received %d", len(args)))
			}
			if len(args) == 1 && strings.TrimSpace(fileFlag) != "" {
				return usageError("pass file once: as the <file> argument or via --file, not both")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageRequested(cmd) {
				return emitUsageKDL(cmd, cmd.OutOrStdout())
			}
			rawFile := strings.TrimSpace(fileFlag)
			if len(args) == 1 {
				rawFile = strings.TrimSpace(args[0])
			}
			if rawFile == "" {
				return output.UsageHelpError(cmd, errors.New("missing required argument <file> (files/<id> or bare <id>)"))
			}
			return runFilesDownload(cmd, rawFile, outFlag)
		},
	}

	helpMeta(cmd, "writes to ./<id>[.<ext>] · prints path on stdout",
		"https://aistudio.google.com/docs/files",
		"inspect file metadata via gemini-api files get")

	cmd.Flags().StringVar(&outFlag, "out", "", "Write the downloaded file to this path, directory, or \"-\" for stdout (default: ./<id>[.<ext>])")
	cmd.Flags().StringVarP(&fileFlag, "file", "f", "", "File resource name (files/<id> or bare <id>)")
	_ = cmd.Flags().MarkHidden("file")

	declareInteractive(cmd, interactive.CommandSpec{Args: []interactive.ArgSpec{{
		Name: "file", Summary: "File ID to download (files/<id> or bare <id>)", Required: true,
		SatisfiedBy: []string{"file"},
	}}})
	return cmd
}

func runFilesDownload(cmd *cobra.Command, rawFile, outFlag string) error {
	bareID, err := normalizeFilePositional(rawFile)
	if err != nil {
		return usageError(err.Error())
	}

	toStdout := strings.TrimSpace(outFlag) == "-"
	if toStdout && wantsEnvelope(cmd) {
		return usageError("cannot combine --out - with structured output (--output-format or --jq)")
	}

	t, err := newRawTransport(cmd)
	if err != nil {
		return err
	}

	downloadURL := t.apiURL(fmt.Sprintf("download/%s/files/%s:download?alt=media",
		url.PathEscape(t.apiVersion),
		url.PathEscape(bareID),
	))

	req, err := t.newRequest(cmd.Context(), http.MethodGet, downloadURL, nil)
	if err != nil {
		return output.Error(cmd, err)
	}
	req.Header.Set("Accept", "application/octet-stream, */*")

	if isDryRun(cmd) {
		res, err := t.do(req)
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		if err != nil {
			return output.Error(cmd, err)
		}
		return nil
	}

	res, err := doFileDownloadWithSafeRedirects(cmd, t, downloadURL)
	if err != nil {
		return output.Error(cmd, err)
	}
	defer res.Body.Close()

	mimeType := normalizeContentType(res.Header.Get("Content-Type"))

	if toStdout {
		if _, err := io.Copy(cmd.OutOrStdout(), res.Body); err != nil {
			return output.Error(cmd, fmt.Errorf("write downloaded file to stdout: %w", err))
		}
		return nil
	}

	defaultName := defaultFileDownloadName(bareID, res.Header.Get("Content-Disposition"), mimeType)
	localPath, err := resolveEnvironmentDownloadPath(outFlag, defaultName)
	if err != nil {
		return err
	}

	written, err := writeArtifactStream(localPath, res.Body, "files/"+bareID)
	if err != nil {
		return output.Error(cmd, err)
	}

	envelope := map[string]any{
		"file":       "files/" + bareID,
		"path":       localPath,
		"size_bytes": int(written),
	}
	if mimeType != "" {
		envelope["mime_type"] = mimeType
	}
	return emitResult(cmd, localPath, envelope)
}

func doFileDownloadWithSafeRedirects(cmd *cobra.Command, t *rawTransport, startURL string) (*http.Response, error) {
	currentURL := startURL
	for hop := 0; hop <= maxFileDownloadRedirects; hop++ {
		req, err := t.newRequest(cmd.Context(), http.MethodGet, currentURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/octet-stream, */*")

		res, err := t.do(req)
		if err == nil {
			return res, nil
		}

		var sdkErr *sdkerrors.SDKDefaultError
		if !errors.As(err, &sdkErr) || sdkErr == nil || sdkErr.RawResponse == nil {
			return nil, err
		}
		if !isRedirectStatus(sdkErr.StatusCode) {
			return nil, err
		}
		loc := strings.TrimSpace(sdkErr.RawResponse.Header.Get("Location"))
		if loc == "" {
			return nil, err
		}
		base, parseErr := url.Parse(currentURL)
		if parseErr != nil {
			return nil, err
		}
		next, parseErr := base.Parse(loc)
		if parseErr != nil {
			return nil, err
		}
		nextURL := next.String()
		if !t.sameService(nextURL) {
			return nil, runtimeError(fmt.Sprintf("refusing to follow download redirect to untrusted host %q", next.Host))
		}
		currentURL = nextURL
	}
	return nil, runtimeError(fmt.Sprintf("too many redirects while downloading file (limit: %d)", maxFileDownloadRedirects))
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func normalizeContentType(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		if i := strings.Index(raw, ";"); i >= 0 {
			raw = raw[:i]
		}
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return strings.ToLower(strings.TrimSpace(mt))
}

func defaultFileDownloadName(bareID, contentDisposition, mimeType string) string {
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			if name := sanitizeDownloadBasename(params["filename"]); name != "" {
				return name
			}
		}
	}
	ext := downloadExtensionForMIME(mimeType)
	if ext != "" && !strings.HasSuffix(strings.ToLower(bareID), ext) {
		return bareID + ext
	}
	return bareID
}

func sanitizeDownloadBasename(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	// Strip any path separators (both POSIX and Windows) so server headers can
	// never escape the target directory.
	cleaned = strings.ReplaceAll(cleaned, "\\", "/")
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	return base
}

func downloadExtensionForMIME(mimeType string) string {
	switch mimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "video/mp4":
		return ".mp4"
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "application/json":
		return ".json"
	case "", "application/octet-stream":
		return ""
	}
	if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 {
		return exts[0]
	}
	return ""
}
