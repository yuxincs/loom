package httpapi

import (
	"net/http"
	"strconv"

	"github.com/yuxincs/loom/backend/internal/problem"
)

func (s *server) getImage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	imageID, err := strconv.ParseInt(r.PathValue("imageId"), 10, 64)
	if err != nil {
		return problem.ErrMissing
	}
	select {
	case s.render <- struct{}{}:
		defer func() { <-s.render }()
	case <-r.Context().Done():
		return r.Context().Err()
	}

	data, err := s.lib.Images.Get(r.Context(), id, imageID)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "image/png")
	_, err = w.Write(data)
	return err
}
