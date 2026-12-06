package cmd

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/SheltonZhu/115driver/cli/internal/output"
	"github.com/SheltonZhu/115driver/pkg/driver"
)

// uploadSkipFlag leaves a file unuploaded when it cannot be rapid-uploaded
// (秒传) and is larger than the given number of gigabytes. 0 disables it.
//
// The flag and its policy live in this file rather than in upload.go so the
// hook points there stay minimal and easy to re-apply when merging upstream
// (the hook list is in DEVLOG.md, section 10).
const uploadSkipFlag = "skip-non-rapid-over-gb"

var uploadSkipOverGB float64

func init() {
	uploadCmd.Flags().Var(&nonNegativeFloat{target: &uploadSkipOverGB}, uploadSkipFlag,
		"Skip, instead of uploading, files larger than N GB that cannot be rapid-uploaded (0 disables)")
}

// nonNegativeFloat is a pflag.Value for float flags that rejects negative and
// non-finite values at parse time.
type nonNegativeFloat struct {
	target *float64
}

func (v *nonNegativeFloat) String() string {
	return strconv.FormatFloat(*v.target, 'f', -1, 64)
}

func (v *nonNegativeFloat) Set(s string) error {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return errors.New("must be a number")
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return errors.New("must be a non-negative number")
	}
	*v.target = f
	return nil
}

func (v *nonNegativeFloat) Type() string { return "float" }

// nonRapidSkipOptions returns the driver options implementing uploadSkipFlag,
// or nil when the skip is disabled.
func nonRapidSkipOptions() []driver.UploadMultipartOption {
	if uploadSkipOverGB <= 0 {
		return nil
	}
	limit := int64(math.Min(uploadSkipOverGB*float64(driver.GB), math.MaxInt64))
	threshold := strconv.FormatFloat(uploadSkipOverGB, 'f', -1, 64) + " GB"
	return []driver.UploadMultipartOption{driver.UploadMultipartWithFallbackGuard(func(fileSize int64) error {
		if fileSize <= limit {
			return nil
		}
		return &skippedUpload{
			reason: fmt.Sprintf("not eligible for rapid upload and larger than %s (--%s)", threshold, uploadSkipFlag),
		}
	})}
}

// skippedUpload is the guard error for a file that is deliberately left
// unuploaded. uploader.record turns it into a non-failure outcome.
type skippedUpload struct {
	reason string
}

func (e *skippedUpload) Error() string { return e.reason }

func asSkippedUpload(err error) (*skippedUpload, bool) {
	var skip *skippedUpload
	if errors.As(err, &skip) {
		return skip, true
	}
	return nil, false
}

// recordSkipped records a deliberate skip. It is not a failure, so the exit
// code stays successful, but the skip is announced on stdout in text mode and
// flagged in the JSON results.
func (u *uploader) recordSkipped(localPath, remoteDir string, size int64, skip *skippedUpload) {
	u.outcomes = append(u.outcomes, uploadOutcome{
		LocalPath: localPath,
		RemoteDir: remoteDir,
		Size:      size,
		Skipped:   true,
		Reason:    skip.reason,
	})
	if u.jsonMode {
		return
	}
	fmt.Printf("Skipped: %s (%s): %s\n", localPath, output.FormatFileSize(size), skip.reason)
}
