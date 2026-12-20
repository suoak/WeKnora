package router

import "io"

// Recheck anonymous eligibility around storage IO: an unregistered legacy
// rendering can gain a protected owner while a download is in progress.
type anonymousFileReader struct {
	io.ReadCloser
	check func() error
}

func (r *anonymousFileReader) Read(buffer []byte) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	n, err := r.ReadCloser.Read(buffer)
	if denied := r.check(); denied != nil {
		clear(buffer[:n])
		return 0, denied
	}
	return n, err
}

type anonymousSeekFileReader struct {
	*anonymousFileReader
	seeker io.Seeker
}

func (r *anonymousSeekFileReader) Seek(offset int64, whence int) (int64, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	return r.seeker.Seek(offset, whence)
}

func guardAnonymousFileReader(reader io.ReadCloser, check func() error) io.ReadCloser {
	guarded := &anonymousFileReader{ReadCloser: reader, check: check}
	if seeker, ok := reader.(io.Seeker); ok {
		return &anonymousSeekFileReader{anonymousFileReader: guarded, seeker: seeker}
	}
	return guarded
}
