package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/service/dataset"
	"monitoring_backend/internal/testutil"
)

func TestDatasetStableAfterRepeatedReads(t *testing.T) {
	db := testutil.NewLectureDB(t, t.Context(), "../../migrations")
	h := New(&config.Config{}, db, auth.NewJWTManager("dataset-test", time.Minute)).server.Handler
	read := func() []dataset.StudentResponse {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/service/dataset", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("dataset returned HTTP %d", w.Code)
		}
		var result dataset.DatasetResponse
		dec := json.NewDecoder(w.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result.UsersData
	}
	if read() != nil {
		t.Fatal("empty dataset must preserve users_data: null")
	}
	if _, err := db.Exec(t.Context(), `
		INSERT INTO cores.users(isu, first_name, last_name)
			VALUES ('000001','Test','One'), ('000002','Test','Two');
		INSERT INTO cores.face_images(student_id, left_face, right_face, full_face,
			left_face_embedding, right_face_embedding, full_face_embedding)
		VALUES ('000001','','','','{1,2}','{3,4}','{5,6}'),
		       ('000002','','','','{-1,-2}','{-3,-4}','{-5,-6}');
	`); err != nil {
		t.Fatal(err)
	}
	want := map[string]dataset.StudentResponse{
		"000001": {UserID: "000001", LeftFaceEmbedding: []float32{1, 2}, RightFaceEmbedding: []float32{3, 4}, CenterFaceEmbedding: []float32{5, 6}},
		"000002": {UserID: "000002", LeftFaceEmbedding: []float32{-1, -2}, RightFaceEmbedding: []float32{-3, -4}, CenterFaceEmbedding: []float32{-5, -6}},
	}
	for range 2 {
		got := make(map[string]dataset.StudentResponse)
		rows := read()
		for _, row := range rows {
			got[row.UserID] = row
		}
		if len(rows) != len(want) || !reflect.DeepEqual(got, want) {
			t.Fatal("dataset changed student IDs, row count or vectors")
		}
	}
}
