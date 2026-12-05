package user

import (
	"bytes"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"time"
)

const maxFacePhotoPixels = 25 * 1000 * 1000
const faceUploadReadTimeout = 60 * time.Second
const faceUploadProcessingTimeout = 90 * time.Second

type faceUploadError struct {
	status  int
	message string
}

func (e *faceUploadError) Error() string { return e.message }

func parseAddUserFacesRequest(r *http.Request, isu string, maxPhotoMiB int) (AddUserFacesRequest, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return AddUserFacesRequest{}, err
	}

	request := AddUserFacesRequest{ISU: isu}
	slots := map[string]struct {
		label string
		data  *[]byte
	}{
		"left_face":   {"Левая", &request.LeftFacePhoto},
		"right_face":  {"Правая", &request.RightFacePhoto},
		"center_face": {"Фронтальная", &request.CenterFacePhoto},
	}
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return AddUserFacesRequest{}, err
		}

		slot, ok := slots[part.FormName()]
		if !ok || *slot.data != nil || part.FileName() == "" {
			return AddUserFacesRequest{}, &faceUploadError{http.StatusBadRequest, "Разрешено по одному файлу на каждый ракурс, всего до трёх фотографий."}
		}
		data, err := readFacePhoto(part, slot.label, maxPhotoMiB)
		if err != nil {
			return AddUserFacesRequest{}, err
		}
		*slot.data = data
	}
	// The closing boundary may be followed by extra bytes in a streamed request.
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return AddUserFacesRequest{}, err
	}
	if request.LeftFacePhoto == nil && request.RightFacePhoto == nil && request.CenterFacePhoto == nil {
		return AddUserFacesRequest{}, &faceUploadError{http.StatusBadRequest, "Выберите хотя бы одну фотографию."}
	}
	return request, nil
}

func readFacePhoto(reader io.Reader, label string, maxPhotoMiB int) ([]byte, error) {
	maxBytes := int64(maxPhotoMiB) << 20
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, &faceUploadError{http.StatusRequestEntityTooLarge, fmt.Sprintf("%s фотография: максимальный размер файла — %d МБ.", label, maxPhotoMiB)}
	}
	if len(data) == 0 {
		return nil, &faceUploadError{http.StatusBadRequest, fmt.Sprintf("%s фотография: файл пустой.", label)}
	}
	info, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, &faceUploadError{http.StatusUnsupportedMediaType, fmt.Sprintf("%s фотография: выберите исправный файл JPEG или PNG.", label)}
	}
	if info.Width <= 0 || info.Height <= 0 || info.Width > maxFacePhotoPixels/info.Height {
		return nil, &faceUploadError{http.StatusBadRequest, fmt.Sprintf("%s фотография: максимальное разрешение — 25 Мп.", label)}
	}
	return data, nil
}
