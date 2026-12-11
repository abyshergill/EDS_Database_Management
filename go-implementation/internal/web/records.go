package web

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

const recordsPageSize = 15

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// loadRecord fetches the {id} record or writes a 404.
func (s *Server) loadRecord(w http.ResponseWriter, r *http.Request) *store.Record {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return nil
	}
	rec, err := s.store.RecordByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return nil
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil
	}
	return rec
}

func (s *Server) recordList(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	records, page, err := s.store.ListRecords(r.Context(), query, r.URL.Query().Get("page"), recordsPageSize)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	stats, err := s.store.RecordStats(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "record_list", "records", struct {
		Records []*store.Record
		Page    store.Page
		Query   string
		Stats   store.Stats
	}{records, page, query, stats})
}

func (s *Server) recordDetail(w http.ResponseWriter, r *http.Request) {
	rec := s.loadRecord(w, r)
	if rec == nil {
		return
	}
	history, err := s.store.RecordHistory(r.Context(), rec.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "record_detail", "records", struct {
		Record  *store.Record
		History []*store.HistoryEntry
	}{rec, history})
}

type recordFormData struct {
	Form   *form
	Record *store.Record // nil when creating
	IsNew  bool
}

// upload is a validated image from the form, not yet written to disk.
type upload struct {
	ext  string
	data []byte
}

// parseRecordForm reads and validates the record form into rec. It returns
// the new images (by kind) that should be stored.
func parseRecordForm(r *http.Request, rec *store.Record, f *form) map[string]*upload {
	rec.Component = strings.TrimSpace(r.PostFormValue("component"))
	rec.VHXRemark = r.PostFormValue("vhx_remark")
	rec.EDSRemark = r.PostFormValue("eds_remark")
	rec.Remark = r.PostFormValue("remark")
	for k, v := range map[string]string{"component": rec.Component, "vhx_remark": rec.VHXRemark, "eds_remark": rec.EDSRemark, "remark": rec.Remark} {
		f.Values[k] = v
	}
	f.Checked["remove_vhx_image"] = r.PostFormValue("remove_vhx_image") != ""
	f.Checked["remove_eds_image"] = r.PostFormValue("remove_eds_image") != ""

	if rec.Component == "" {
		f.add("component", "Component name is required.")
	} else if utf8.RuneCountInString(rec.Component) > 255 {
		f.add("component", "Ensure this value has at most 255 characters.")
	}

	uploads := map[string]*upload{}
	for _, kind := range []string{"vhx", "eds"} {
		field := kind + "_image"
		file, hdr, err := r.FormFile(field)
		if errors.Is(err, http.ErrMissingFile) || errors.Is(err, http.ErrNotMultipart) {
			continue
		}
		if err != nil {
			f.add(field, "The submitted file could not be read.")
			continue
		}
		data, err := store.ReadAllLimited(file, store.MaxImageSize)
		file.Close()
		if err != nil {
			f.add(field, "The submitted file could not be read.")
			continue
		}
		if hdr.Filename == "" || len(data) == 0 {
			continue
		}
		ext, err := store.ValidateImage(hdr.Filename, data)
		if err != nil {
			f.add(field, err.Error())
			continue
		}
		uploads[kind] = &upload{ext: ext, data: data}
	}
	return uploads
}

// storeUploads writes new images and applies them (and removals) to rec. It
// returns the newly written files so they can be removed if saving fails.
func (s *Server) storeUploads(rec *store.Record, uploads map[string]*upload, f *form) ([]string, error) {
	var written []string
	for _, kind := range []string{"vhx", "eds"} {
		dst := &rec.VHXImage
		if kind == "eds" {
			dst = &rec.EDSImage
		}
		if up := uploads[kind]; up != nil {
			rel, err := s.media.Save(kind, up.ext, up.data)
			if err != nil {
				s.media.Delete(written...)
				return nil, err
			}
			written = append(written, rel)
			*dst = rel
		} else if f.Checked["remove_"+kind+"_image"] {
			*dst = ""
		}
	}
	return written, nil
}

func (s *Server) recordCreate(w http.ResponseWriter, r *http.Request) {
	f := newForm()
	if r.Method == http.MethodPost {
		rec := &store.Record{}
		uploads := parseRecordForm(r, rec, f)
		if f.Valid() {
			written, err := s.storeUploads(rec, uploads, f)
			if err == nil {
				err = s.store.CreateRecord(r.Context(), rec, userFrom(r))
			}
			if err != nil {
				s.media.Delete(written...)
				s.serverError(w, r, err)
				return
			}
			s.flash(r, "success", fmt.Sprintf("Record “%s” created.", rec.Component))
			http.Redirect(w, r, fmt.Sprintf("/records/%d/", rec.ID), http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "record_form", "create", recordFormData{Form: f, IsNew: true})
}

func (s *Server) recordUpdate(w http.ResponseWriter, r *http.Request) {
	rec := s.loadRecord(w, r)
	if rec == nil {
		return
	}
	f := newForm()
	for k, v := range map[string]string{"component": rec.Component, "vhx_remark": rec.VHXRemark, "eds_remark": rec.EDSRemark, "remark": rec.Remark} {
		f.Values[k] = v
	}
	if r.Method == http.MethodPost {
		before := rec.Snap()
		edited := *rec
		uploads := parseRecordForm(r, &edited, f)
		if f.Valid() {
			written, err := s.storeUploads(&edited, uploads, f)
			var changed bool
			if err == nil {
				changed, err = s.store.UpdateRecord(r.Context(), &edited, before, userFrom(r))
			}
			if err != nil {
				s.media.Delete(written...)
				if errors.Is(err, store.ErrNotFound) {
					s.notFound(w, r)
				} else {
					s.serverError(w, r, err)
				}
				return
			}
			// Remove image files that were replaced or cleared.
			for _, pair := range [][2]string{{before.VHXImage, edited.VHXImage}, {before.EDSImage, edited.EDSImage}} {
				if pair[0] != "" && pair[0] != pair[1] {
					s.media.Delete(pair[0])
				}
			}
			if changed {
				s.flash(r, "success", fmt.Sprintf("Record “%s” updated.", edited.Component))
			} else {
				s.flash(r, "info", "No changes were made.")
			}
			http.Redirect(w, r, fmt.Sprintf("/records/%d/", rec.ID), http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "record_form", "", recordFormData{Form: f, Record: rec})
}

func (s *Server) recordDelete(w http.ResponseWriter, r *http.Request) {
	rec := s.loadRecord(w, r)
	if rec == nil {
		return
	}
	if err := s.store.DeleteRecord(r.Context(), rec, userFrom(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
		} else {
			s.serverError(w, r, err)
		}
		return
	}
	s.media.Delete(rec.VHXImage, rec.EDSImage)
	s.flash(r, "success", fmt.Sprintf("Record “%s” deleted.", rec.Component))
	http.Redirect(w, r, "/records/", http.StatusFound)
}

var unsafeFilename = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// recordImage serves an image to logged-in users only (the auth middleware
// guarantees that). ?download=1 sends it as an attachment.
func (s *Server) recordImage(w http.ResponseWriter, r *http.Request) {
	rec := s.loadRecord(w, r)
	if rec == nil {
		return
	}
	kind := r.PathValue("kind")
	var rel string
	switch kind {
	case "vhx":
		rel = rec.VHXImage
	case "eds":
		rel = rec.EDSImage
	}
	if rel == "" {
		s.notFound(w, r)
		return
	}
	fh, err := s.media.Open(rel)
	if err != nil {
		s.notFound(w, r)
		return
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		s.notFound(w, r)
		return
	}
	ext := path.Ext(rel)
	safe := strings.Trim(unsafeFilename.ReplaceAllString(rec.Component, "_"), "._")
	if len(safe) > 100 {
		safe = safe[:100]
	}
	if safe == "" {
		safe = "record"
	}
	filename := fmt.Sprintf("%s_%s%s", safe, strings.ToUpper(kind), ext)
	disposition := "inline"
	if r.URL.Query().Get("download") == "1" {
		disposition = "attachment"
	}
	ctype := mime.TypeByExtension(ext)
	if ctype == "" || !strings.HasPrefix(ctype, "image/") {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disposition, filename))
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, "", st.ModTime(), io.ReadSeeker(fh))
}

const activityPageSize = 25

func (s *Server) activityLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.ActivityFilter{
		Action:    q.Get("action"),
		User:      strings.TrimSpace(q.Get("user")),
		Component: strings.TrimSpace(q.Get("q")),
	}
	entries, page, err := s.store.Activity(r.Context(), filter, q.Get("page"), activityPageSize)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	top, err := s.store.TopUsers(r.Context(), 5)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "activity_log", "activity", struct {
		Entries  []*store.HistoryEntry
		Page     store.Page
		Filter   store.ActivityFilter
		TopUsers []store.UserActivity
	}{entries, page, filter, top})
}
