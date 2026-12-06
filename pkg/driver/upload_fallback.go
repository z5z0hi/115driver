package driver

// UploadMultipartWithFallbackGuard registers guard for
// [Pan115Client.RapidUploadOrByMultipartResumable]. The driver consults it
// whenever rapid upload (秒传) is unavailable and a regular OSS upload is
// about to start or resume. A non-nil error aborts the upload before any file
// data is transferred and is returned to the caller unchanged, so callers can
// use it to report that a file was skipped deliberately. guard is never called
// when rapid upload succeeds. The non-resumable
// [Pan115Client.RapidUploadOrByMultipart] does not consult it.
func UploadMultipartWithFallbackGuard(guard func(fileSize int64) error) UploadMultipartOption {
	return func(o *UploadMultipartOptions) {
		o.FallbackGuard = guard
	}
}

// checkFallbackGuard returns the guard's verdict, or nil when no guard is set.
func (o *UploadMultipartOptions) checkFallbackGuard(fileSize int64) error {
	if o == nil || o.FallbackGuard == nil {
		return nil
	}
	return o.FallbackGuard(fileSize)
}
