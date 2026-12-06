package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SheltonZhu/115driver/cli/internal/checkpoint"
	"github.com/SheltonZhu/115driver/pkg/driver"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)

	original := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = original }()

	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(reader)
		done <- string(data)
	}()
	fn()

	os.Stdout = original
	require.NoError(t, writer.Close())
	return <-done
}

func TestUploadSkipFlagRegistered(t *testing.T) {
	flag := uploadCmd.Flags().Lookup(uploadSkipFlag)
	require.NotNil(t, flag)
	assert.Equal(t, "0", flag.DefValue)
	assert.Contains(t, flag.Usage, "GB")
}

func TestNonNegativeFloatSet(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		err  bool
	}{
		{in: "0", want: 0},
		{in: "5", want: 5},
		{in: "1.5", want: 1.5},
		{in: "-1", err: true},
		{in: "NaN", err: true},
		{in: "Inf", err: true},
		{in: "abc", err: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			var got float64
			value := &nonNegativeFloat{target: &got}
			err := value.Set(tc.in)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.in, value.String())
		})
	}
}

func TestUploadSkipFlagParsing(t *testing.T) {
	t.Cleanup(func() { uploadSkipOverGB = 0 })

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Var(&nonNegativeFloat{target: &uploadSkipOverGB}, uploadSkipFlag, "")

	require.NoError(t, flags.Parse([]string{"--" + uploadSkipFlag, "2.5"}))
	assert.Equal(t, 2.5, uploadSkipOverGB)

	require.Error(t, flags.Parse([]string{"--" + uploadSkipFlag, "-1"}))
}

func TestNonRapidSkipOptions(t *testing.T) {
	t.Cleanup(func() { uploadSkipOverGB = 0 })

	t.Run("disabled when unset", func(t *testing.T) {
		uploadSkipOverGB = 0
		assert.Nil(t, nonRapidSkipOptions())
	})

	t.Run("skips only files larger than the threshold", func(t *testing.T) {
		uploadSkipOverGB = 1.5

		options := driver.DefaultUploadMultipartOptions()
		for _, opt := range nonRapidSkipOptions() {
			opt(options)
		}
		require.NotNil(t, options.FallbackGuard)

		limit := int64(1.5 * float64(driver.GB))
		assert.NoError(t, options.FallbackGuard(limit-1))
		assert.NoError(t, options.FallbackGuard(limit)) // "larger than" is strict

		skip, ok := asSkippedUpload(options.FallbackGuard(limit + 1))
		require.True(t, ok)
		assert.Contains(t, skip.reason, "1.5 GB")
		assert.Contains(t, skip.reason, "--"+uploadSkipFlag)
	})
}

func TestUploaderRecordSkipped(t *testing.T) {
	u := &uploader{}
	const reason = "not eligible for rapid upload and larger than 5 GB (--skip-non-rapid-over-gb)"

	out := captureStdout(t, func() {
		// The driver hands the guard's error back unwrapped, but stay robust.
		u.record("/data/movie.mkv", "/remote", 6<<30, fmt.Errorf("upload: %w", &skippedUpload{reason: reason}))
	})

	require.Len(t, u.outcomes, 1)
	got := u.outcomes[0]
	assert.True(t, got.Skipped)
	assert.Empty(t, got.Error) // a skip must not count as a failed upload
	assert.Equal(t, reason, got.Reason)
	assert.Contains(t, out, "Skipped: /data/movie.mkv (6.00 GB): "+reason)

	data, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"local_path": "/data/movie.mkv",
		"remote_dir": "/remote",
		"size": 6442450944,
		"skipped": true,
		"skip_reason": "not eligible for rapid upload and larger than 5 GB (--skip-non-rapid-over-gb)"
	}`, string(data))
}

func TestUploaderRecordUnaffectedWithoutSkip(t *testing.T) {
	out := captureStdout(t, func() {
		u := &uploader{}
		u.record("/a", "/remote", 1, errors.New("boom"))
		u.record("/b", "/remote", 2, nil)

		require.Len(t, u.outcomes, 2)
		assert.Equal(t, "boom", u.outcomes[0].Error)
		assert.False(t, u.outcomes[0].Skipped)
		assert.Empty(t, u.outcomes[1].Error)
		assert.False(t, u.outcomes[1].Skipped)

		data, err := json.Marshal(u.outcomes)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "skipped")
		assert.NotContains(t, string(data), "skip_reason")
	})
	assert.Equal(t, "Upload failed: /a: boom\nUpload complete: b -> /remote\n", out)
}

// cannedUploadTransport serves canned JSON for the 115 upload endpoints, so
// the CLI upload flow can run offline. See
// pkg/driver/upload_fallback_test.go for the driver-level counterpart.
type cannedUploadTransport struct {
	initStatus int
}

func (t *cannedUploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{"state":false,"error":"mock API"}`
	if strings.HasSuffix(req.URL.Path, "initupload.php") {
		body = fmt.Sprintf(`{"status":%d}`, t.initStatus)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// newOfflineUploader returns an uploader wired to a canned 115 endpoint and
// the path of a 2 MiB local file named movie.mkv. initStatus is the initupload
// result: 2 means rapid upload succeeded, 1 means a regular upload is needed.
func newOfflineUploader(t *testing.T, initStatus int) (*uploader, string) {
	t.Helper()
	client := driver.New(driver.WithClient(&http.Client{
		Transport: &cannedUploadTransport{initStatus: initStatus},
	}))
	client.UserID = 1
	client.Userkey = "offline-test"
	client.UploadMetaInfo = &driver.UploadMetaInfo{SizeLimit: 1 << 40}

	path := filepath.Join(t.TempDir(), "movie.mkv")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(2<<20))
	require.NoError(t, f.Close())

	return &uploader{
		client:    client,
		store:     &checkpoint.Store{Dir: filepath.Join(t.TempDir(), "checkpoints")},
		remoteDir: "/remote",
	}, path
}

func TestUploaderSkipNonRapidOverGB(t *testing.T) {
	t.Cleanup(func() { uploadSkipOverGB = 0 })
	const threshold = 0.001 // 1 MiB, i.e. half of the test file

	t.Run("not rapid-uploaded and above the threshold", func(t *testing.T) {
		uploadSkipOverGB = threshold
		u, path := newOfflineUploader(t, 1)

		out := captureStdout(t, func() { u.uploadFile("0", path, "/remote") })

		require.Len(t, u.outcomes, 1)
		assert.True(t, u.outcomes[0].Skipped)
		assert.Empty(t, u.outcomes[0].Error)
		assert.Contains(t, out, "Skipped: "+path+" (2.00 MB): not eligible for rapid upload and larger than 0.001 GB")
		assert.NoDirExists(t, u.store.Dir) // no upload was started, nothing to resume
	})

	t.Run("not rapid-uploaded but below the threshold still uploads", func(t *testing.T) {
		uploadSkipOverGB = 1
		u, path := newOfflineUploader(t, 1)

		captureStdout(t, func() { u.uploadFile("0", path, "/remote") })

		require.Len(t, u.outcomes, 1)
		assert.False(t, u.outcomes[0].Skipped)
		assert.NotEmpty(t, u.outcomes[0].Error) // failed at the canned OSS endpoint
	})

	t.Run("rapid upload success is unaffected", func(t *testing.T) {
		uploadSkipOverGB = threshold
		u, path := newOfflineUploader(t, 2)

		out := captureStdout(t, func() { u.uploadFile("0", path, "/remote") })

		require.Len(t, u.outcomes, 1)
		assert.False(t, u.outcomes[0].Skipped)
		assert.Empty(t, u.outcomes[0].Error)
		assert.Contains(t, out, "Upload complete: movie.mkv -> /remote")
	})

	t.Run("resumed session above the threshold", func(t *testing.T) {
		uploadSkipOverGB = threshold
		u, path := newOfflineUploader(t, 2)
		info, err := os.Stat(path)
		require.NoError(t, err)
		chunks, err := driver.SplitFile(path, info.Size())
		require.NoError(t, err)
		require.NotEmpty(t, chunks)
		// A live OSS session only exists because rapid upload failed earlier.
		require.NoError(t, u.store.Save(&driver.UploadCheckpoint{
			Version:   driver.CheckpointVersion,
			Path:      path,
			FileName:  "movie.mkv",
			FileSize:  info.Size(),
			ModTime:   info.ModTime().UnixNano(),
			DirID:     "0",
			OSSParams: driver.UploadOSSParams{Bucket: "bucket", Object: "object"},
			UploadID:  "upload-id",
			PartSize:  chunks[0].Size,
			Parts:     []driver.UploadedPart{{Number: 1, ETag: "etag", Size: chunks[0].Size}},
		}))

		out := captureStdout(t, func() { u.uploadFile("0", path, "/remote") })

		require.Len(t, u.outcomes, 1)
		assert.True(t, u.outcomes[0].Skipped)
		assert.Contains(t, out, "Skipped: "+path+" (2.00 MB): ")
		// The checkpoint is kept so a later run without the flag can resume.
		matched, _, err := u.store.Match("movie.mkv", info.Size(), info.ModTime().UnixNano())
		require.NoError(t, err)
		require.NotNil(t, matched)
		assert.Equal(t, "upload-id", matched.UploadID)
	})
}
