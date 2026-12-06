package driver

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cannedTransport serves canned JSON for the upload endpoints so the upload
// flow can be exercised without touching the network.
type cannedTransport struct {
	initStatus int
	requests   []string
}

func (t *cannedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.requests = append(t.requests, req.URL.Path)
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

// newOfflineUploadClient returns a client whose upload endpoints are served
// by a cannedTransport. initStatus is the status returned by initupload:
// 2 means rapid upload succeeded, 1 means a regular upload is required.
func newOfflineUploadClient(initStatus int) (*Pan115Client, *cannedTransport) {
	tr := &cannedTransport{initStatus: initStatus}
	client := New(WithClient(&http.Client{Transport: tr}))
	// Pre-filled upload info keeps UploadAvailable() off the network.
	client.UserID = 1
	client.Userkey = "offline-test"
	client.UploadMetaInfo = &UploadMetaInfo{SizeLimit: 1 << 40}
	return client, tr
}

func newUploadTestFile(t *testing.T, size int64) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "upload-*.bin")
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// liveSessionCheckpoint returns a checkpoint that resolves to a resumable OSS
// session, i.e. one that only exists because rapid upload failed earlier.
func liveSessionCheckpoint(t *testing.T, f *os.File, dirID, fileName string, fileSize int64) *UploadCheckpoint {
	t.Helper()
	chunks, err := SplitFile(f.Name(), fileSize)
	require.NoError(t, err)
	require.NotEmpty(t, chunks)
	return &UploadCheckpoint{
		Version:   checkpointVersion,
		FileName:  fileName,
		FileSize:  fileSize,
		DirID:     dirID,
		OSSParams: UploadOSSParams{Bucket: "bucket", Object: "object"},
		UploadID:  "upload-id",
		PartSize:  chunks[0].Size,
	}
}

func TestUploadMultipartWithFallbackGuard(t *testing.T) {
	r := assert.New(t)

	options := DefaultUploadMultipartOptions()
	r.NoError(options.checkFallbackGuard(1)) // no guard: never blocks

	errVeto := errors.New("vetoed")
	UploadMultipartWithFallbackGuard(func(int64) error { return errVeto })(options)
	r.ErrorIs(options.checkFallbackGuard(0), errVeto)

	var gotSize int64
	UploadMultipartWithFallbackGuard(func(fileSize int64) error {
		gotSize = fileSize
		return nil
	})(options)
	r.NoError(options.checkFallbackGuard(42))
	r.Equal(int64(42), gotSize)
}

func TestResumableUploadFallbackGuard(t *testing.T) {
	const (
		fileSize = 200 * KB
		dirID    = "0"
		fileName = "a.bin"
	)
	errVeto := errors.New("vetoed by guard")

	t.Run("rapid upload success never consults the guard", func(t *testing.T) {
		client, tr := newOfflineUploadClient(2)
		f := newUploadTestFile(t, fileSize)

		called := false
		err := client.RapidUploadOrByMultipartResumable(dirID, fileName, fileSize, f, nil, nil,
			UploadMultipartWithFallbackGuard(func(int64) error {
				called = true
				return errVeto
			}))
		require.NoError(t, err)
		assert.False(t, called)
		assert.Len(t, tr.requests, 1) // initupload only
	})

	t.Run("rapid upload unavailable and guard vetoes", func(t *testing.T) {
		client, tr := newOfflineUploadClient(1)
		f := newUploadTestFile(t, fileSize)

		var gotSize int64
		err := client.RapidUploadOrByMultipartResumable(dirID, fileName, fileSize, f, nil, nil,
			UploadMultipartWithFallbackGuard(func(fileSize int64) error {
				gotSize = fileSize
				return errVeto
			}))
		require.ErrorIs(t, err, errVeto)
		assert.Equal(t, int64(fileSize), gotSize)
		assert.Len(t, tr.requests, 1) // stopped before the OSS token request
	})

	t.Run("rapid upload unavailable and guard allows", func(t *testing.T) {
		client, tr := newOfflineUploadClient(1)
		f := newUploadTestFile(t, fileSize)

		err := client.RapidUploadOrByMultipartResumable(dirID, fileName, fileSize, f, nil, nil,
			UploadMultipartWithFallbackGuard(func(int64) error { return nil }))
		require.Error(t, err) // the canned OSS token endpoint rejects the call
		assert.NotErrorIs(t, err, errVeto)
		require.Len(t, tr.requests, 2)
		assert.True(t, strings.HasSuffix(tr.requests[1], "gettoken.php"))
	})

	t.Run("resumed session and guard vetoes", func(t *testing.T) {
		client, tr := newOfflineUploadClient(2)
		f := newUploadTestFile(t, fileSize)
		ckpt := liveSessionCheckpoint(t, f, dirID, fileName, fileSize)

		var gotSize int64
		err := client.RapidUploadOrByMultipartResumable(dirID, fileName, fileSize, f, ckpt, nil,
			UploadMultipartWithFallbackGuard(func(fileSize int64) error {
				gotSize = fileSize
				return errVeto
			}))
		require.ErrorIs(t, err, errVeto)
		assert.Equal(t, int64(fileSize), gotSize)
		assert.Empty(t, tr.requests) // vetoed before any network access
	})

	t.Run("resumed session without guard proceeds", func(t *testing.T) {
		client, tr := newOfflineUploadClient(2)
		f := newUploadTestFile(t, fileSize)
		ckpt := liveSessionCheckpoint(t, f, dirID, fileName, fileSize)

		err := client.RapidUploadOrByMultipartResumable(dirID, fileName, fileSize, f, ckpt, nil)
		require.Error(t, err) // the canned OSS token endpoint rejects the call
		assert.NotErrorIs(t, err, errVeto)
		require.Len(t, tr.requests, 1)
		assert.True(t, strings.HasSuffix(tr.requests[0], "gettoken.php"))
	})
}
