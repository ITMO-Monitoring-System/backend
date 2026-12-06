package user

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"net/http"
	"testing"

	"monitoring_backend/internal/config"
)

func TestReadFacePhotoDefaultSizeLimit(t *testing.T) {
	limit := (config.FaceUploadConfig{}).PhotoLimitMiB()
	if limit != 5 {
		t.Fatalf("default photo limit = %d MiB, want 5", limit)
	}
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	const limitBytes = 5 << 20
	photo := make([]byte, limitBytes+1)
	copy(photo, imageData.Bytes())

	data, err := readFacePhoto(bytes.NewReader(photo[:limitBytes]), "Левая", limit)
	if err != nil || len(data) != limitBytes {
		t.Fatalf("photo at the limit: got %d bytes, %v", len(data), err)
	}
	_, err = readFacePhoto(bytes.NewReader(photo), "Левая", limit)
	var uploadErr *faceUploadError
	if !errors.As(err, &uploadErr) || uploadErr.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("photo over the limit: want 413, got %v", err)
	}
}
