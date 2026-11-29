package storage

// SetResultLimits lowers the size limits so tests do not need objects of
// hundreds of megabytes. It must be called before the first download.
func SetResultLimits(s *S3Client, objectBytes, decodedBytes int64) {
	s.maxObjectBytes = objectBytes
	s.maxDecodedBytes = decodedBytes
}
