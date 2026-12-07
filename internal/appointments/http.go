// Package appointments serves a doctor's recordings, transcripts and cards.
package appointments

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/nikenesx/aura-server/internal/audio"
	"github.com/nikenesx/aura-server/internal/auth"
	"github.com/nikenesx/aura-server/internal/card"
	"github.com/nikenesx/aura-server/internal/httpx"
	"github.com/nikenesx/aura-server/internal/jobs"
	"github.com/nikenesx/aura-server/internal/review"
	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/vetmanager"
)

const (
	defaultPage = 30
	maxPage     = 100
)

type Store interface {
	CreateAppointment(ctx context.Context, a store.Appointment) error
	Appointment(ctx context.Context, id, userID string) (store.Appointment, error)
	ListAppointments(ctx context.Context, userID string, before time.Time, limit int) ([]store.Appointment, error)
	SaveCardEdit(ctx context.Context, id, userID string, card json.RawMessage, ip string) error
	RestartCard(ctx context.Context, id, userID string, progress int) error
	TouchUpload(ctx context.Context, id, userID string) error
	FinishUpload(ctx context.Context, id, userID string) error
	DeleteUploading(ctx context.Context, id, userID string) error
	Audit(ctx context.Context, e store.Event) error
	SetPatient(ctx context.Context, id, userID string, admissionID, patientID *int64, patient json.RawMessage) error
	SaveCardOnly(ctx context.Context, id string, card json.RawMessage) error
	CreateReview(ctx context.Context, n store.NewReview) (store.Review, bool, error)
	LatestReview(ctx context.Context, appointmentID string) (store.Review, error)
}

// Patients links a recording to the clinic's VetManager record. Nil when the
// server has no VetManager integration.
type Patients interface {
	Link(ctx context.Context, user store.User, admissionID, patientID int64) (vetmanager.Link, error)
}

type Worker interface {
	Notify()
	NotifyCards()
	CardsEnabled() bool
	NotifyReviews()
	ReviewsEnabled() bool
}

// S3 allows at most 10000 parts in one multipart upload.
const maxParts = 10000

// maxPartsPerRequest bounds one presign call.
const maxPartsPerRequest = 100

// allowedExt is what the desktop app lets a doctor pick.
var allowedExt = map[string]struct{}{
	".wav": {}, ".mp3": {}, ".m4a": {}, ".ogg": {}, ".flac": {}, ".aac": {}, ".opus": {}, ".mp4": {},
}

type Handler struct {
	db     Store
	audio  audio.Store
	worker Worker
	// Patients is optional: without it vm_* ids in a request are refused.
	Patients Patients
	// ReviewClinics, when not empty, limits card reviews to those clinics (ids):
	// a pilot before everybody gets the button. ReviewModel is recorded with
	// each review.
	ReviewClinics map[string]bool
	ReviewModel   string
	// MaxUpload caps one recording. UploadTimeout is how long a legacy
	// multipart upload may take, far past the server's default read deadline.
	MaxUpload     int64
	UploadTimeout time.Duration
	// PartSize is the multipart piece the client is told to send.
	PartSize    int64
	PartURLTTL  time.Duration
	AudioURLTTL time.Duration
}

func NewHandler(db Store, recordings audio.Store, worker Worker) *Handler {
	return &Handler{
		db:            db,
		audio:         recordings,
		worker:        worker,
		MaxUpload:     512 << 20,
		UploadTimeout: 30 * time.Minute,
		PartSize:      16 << 20,
		PartURLTTL:    time.Hour,
		AudioURLTTL:   15 * time.Minute,
	}
}

func (h *Handler) Routes(r chi.Router) {
	r.Post("/v1/appointments", h.Create)
	r.Get("/v1/appointments", h.List)
	r.Get("/v1/appointments/{id}", h.Get)
	r.Put("/v1/appointments/{id}/card", h.SaveCard)
	r.Put("/v1/appointments/{id}/patient", h.SetPatient)
	r.Post("/v1/appointments/{id}/card/regenerate", h.Regenerate)
	r.Post("/v1/appointments/{id}/review", h.RequestReview)
	r.Get("/v1/appointments/{id}/review", h.GetReview)
	r.Get("/v1/appointments/{id}/audio", h.Audio)
	r.Post("/v1/appointments/{id}/upload/parts", h.UploadParts)
	r.Get("/v1/appointments/{id}/upload", h.UploadState)
	r.Post("/v1/appointments/{id}/upload/complete", h.UploadComplete)
	r.Delete("/v1/appointments/{id}/upload", h.UploadCancel)
}

// Create starts an appointment. A JSON body {filename, size_bytes} begins a
// direct-to-S3 upload; a multipart "file" field is the older way, where the
// bytes pass through this server on their way to S3.
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "application/json" {
		h.createUpload(w, r)
		return
	}
	h.createLegacy(w, r)
}

func (h *Handler) partCount(size int64) int {
	return int((size + h.PartSize - 1) / h.PartSize)
}

func (h *Handler) createUpload(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	var req struct {
		Filename    string `json:"filename"`
		SizeBytes   int64  `json:"size_bytes"`
		ContentType string `json:"content_type"`
		// The VetManager visit or patient this recording is about, when the
		// doctor started it from the schedule or a patient search.
		VMAdmissionID int64 `json:"vm_admission_id"`
		VMPatientID   int64 `json:"vm_patient_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {\"filename\", \"size_bytes\"}")
		return
	}
	filename := cleanFilename(req.Filename)
	ext := strings.ToLower(filepath.Ext(filename))
	if _, ok := allowedExt[ext]; !ok {
		httpx.WriteError(w, http.StatusBadRequest, "unsupported audio format")
		return
	}
	switch {
	case req.SizeBytes <= 0:
		httpx.WriteError(w, http.StatusBadRequest, "size_bytes must be positive")
		return
	case req.SizeBytes > h.MaxUpload || h.partCount(req.SizeBytes) > maxParts:
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "audio is too large")
		return
	}
	contentType := audio.ContentType(filename)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Resolve the patient before anything is created in S3. A VetManager that
	// does not answer must not stop a doctor from recording: the recording goes
	// ahead unlinked and the app can link it later.
	var link *vetmanager.Link
	wantLink := req.VMAdmissionID != 0 || req.VMPatientID != 0
	if wantLink {
		l, err := h.link(r.Context(), user, req.VMAdmissionID, req.VMPatientID)
		switch {
		case err == nil:
			link = &l
		case errors.Is(err, vetmanager.ErrUnavailable), errors.Is(err, vetmanager.ErrUnauthorized),
			errors.Is(err, context.DeadlineExceeded):
			slog.Warn("recording without its patient: vetmanager did not answer", "error", err)
		default:
			vetmanager.WriteError(w, err)
			return
		}
	}

	id := store.NewID()
	key := audio.Key(id, ext)
	uploadID, err := h.audio.CreateUpload(r.Context(), key, contentType)
	if err != nil {
		slog.Error("create s3 upload", "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "storage is unavailable")
		return
	}
	appt := store.Appointment{
		ID:          id,
		ClinicID:    user.ClinicID,
		UserID:      user.ID,
		CreatedAt:   time.Now(),
		Filename:    filename,
		AudioKey:    key,
		AudioBytes:  req.SizeBytes,
		Status:      store.StatusUploading,
		UploadID:    uploadID,
		ContentType: contentType,
	}
	if link != nil {
		appt.VMAdmissionID, appt.VMPatientID, appt.Patient = link.AdmissionID, &link.PatientID, link.Snapshot
	}
	err = h.db.CreateAppointment(r.Context(), appt)
	if err != nil {
		_ = h.audio.AbortUpload(context.WithoutCancel(r.Context()), key, uploadID)
		slog.Error("create appointment", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	details := map[string]any{"filename": filename, "size_bytes": req.SizeBytes}
	if link != nil {
		details["vm_patient_id"] = link.PatientID
		if link.AdmissionID != nil {
			details["vm_admission_id"] = *link.AdmissionID
		}
	}
	h.audit(r, user, "upload_create", id, details)
	resp := map[string]any{
		"id":         id,
		"part_size":  h.PartSize,
		"part_count": h.partCount(req.SizeBytes),
	}
	if wantLink {
		resp["patient_linked"] = link != nil
	}
	httpx.WriteJSON(w, http.StatusCreated, resp)
}

// link asks VetManager about the patient; the answer is limited to what Patients allows.
func (h *Handler) link(ctx context.Context, user store.User, admissionID, patientID int64) (vetmanager.Link, error) {
	if h.Patients == nil {
		return vetmanager.Link{}, vetmanager.ErrNotConnected
	}
	return h.Patients.Link(ctx, user, admissionID, patientID)
}

// SetPatient links an appointment to a VetManager visit or patient, or unlinks
// it when the body names neither. A card nobody has edited gets the patient's
// header at once; an edited one is left alone (the doctor can regenerate it).
func (h *Handler) SetPatient(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	var req struct {
		VMAdmissionID int64 `json:"vm_admission_id"`
		VMPatientID   int64 `json:"vm_patient_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be {\"vm_admission_id\"} or {\"vm_patient_id\"}, or {} to unlink")
		return
	}
	user, _ := auth.UserFrom(r.Context())

	if req.VMAdmissionID == 0 && req.VMPatientID == 0 {
		if err := h.db.SetPatient(r.Context(), a.ID, user.ID, nil, nil, nil); err != nil {
			slog.Error("unlink patient", "id", a.ID, "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal error")
			return
		}
		h.audit(r, user, "patient_unlink", a.ID, nil)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"patient": nil, "card_updated": false})
		return
	}

	link, err := h.link(r.Context(), user, req.VMAdmissionID, req.VMPatientID)
	if err != nil {
		vetmanager.WriteError(w, err)
		return
	}
	if err := h.db.SetPatient(r.Context(), a.ID, user.ID, link.AdmissionID, &link.PatientID, link.Snapshot); err != nil {
		slog.Error("link patient", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	details := map[string]any{"vm_patient_id": link.PatientID}
	if link.AdmissionID != nil {
		details["vm_admission_id"] = *link.AdmissionID
	}
	h.audit(r, user, "patient_link", a.ID, details)

	updated := false
	if len(a.Card) > 0 && a.CardEditedAt == nil {
		updated = h.applyPatientToCard(r.Context(), a, link.Snapshot)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"patient": json.RawMessage(link.Snapshot), "card_updated": updated})
}

// applyPatientToCard lays the patient's header over a finished card.
func (h *Handler) applyPatientToCard(ctx context.Context, a store.Appointment, snapshot json.RawMessage) bool {
	var p card.Patient
	if err := json.Unmarshal(snapshot, &p); err != nil {
		return false
	}
	p.At = a.CreatedAt
	c, err := card.Decode(a.Card)
	if err != nil {
		slog.Error("decode stored card", "id", a.ID, "error", err)
		return false
	}
	card.ApplyPatient(c, &p)
	raw, err := json.Marshal(c)
	if err != nil {
		return false
	}
	if err := h.db.SaveCardOnly(ctx, a.ID, raw); err != nil {
		slog.Error("save card header", "id", a.ID, "error", err)
		return false
	}
	return true
}

// createLegacy takes a multipart "file" field and streams it into S3: a long
// recording never sits in memory.
func (h *Handler) createLegacy(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	// An hour of audio on a clinic's uplink takes longer than the server-wide read deadline.
	extendDeadline(http.NewResponseController(w).SetReadDeadline, h.UploadTimeout)
	r.Body = http.MaxBytesReader(w, r.Body, h.MaxUpload+1<<20)

	mr, err := r.MultipartReader()
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "multipart body with a \"file\" field is required")
		return
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			httpx.WriteError(w, http.StatusBadRequest, "multipart field \"file\" is required")
			return
		}
		if err != nil {
			h.uploadError(w, err)
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		h.saveLegacy(w, r, user, part)
		return
	}
}

func (h *Handler) saveLegacy(w http.ResponseWriter, r *http.Request, user store.User, part *multipart.Part) {
	filename := cleanFilename(part.FileName())
	id := store.NewID()
	key := audio.Key(id, safeExt(filename))
	contentType := audio.ContentType(filename)

	n, err := h.audio.Put(r.Context(), key, part, h.MaxUpload, contentType)
	if err != nil {
		_ = h.audio.Delete(context.WithoutCancel(r.Context()), key)
		h.uploadError(w, err)
		return
	}
	if n == 0 {
		_ = h.audio.Delete(r.Context(), key)
		httpx.WriteError(w, http.StatusBadRequest, "audio file is empty")
		return
	}

	err = h.db.CreateAppointment(r.Context(), store.Appointment{
		ID:          id,
		ClinicID:    user.ClinicID,
		UserID:      user.ID,
		CreatedAt:   time.Now(),
		Filename:    filename,
		AudioKey:    key,
		AudioBytes:  n,
		ContentType: contentType,
	})
	if err != nil {
		_ = h.audio.Delete(context.WithoutCancel(r.Context()), key)
		slog.Error("create appointment", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.audit(r, user, "upload_create", id, map[string]any{"filename": filename, "size_bytes": n, "legacy": true})
	h.worker.Notify()
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

func cleanFilename(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "" || name == "." || name == "/" {
		return "audio"
	}
	return name
}

func (h *Handler) uploadError(w http.ResponseWriter, err error) {
	var tooBig *http.MaxBytesError
	if errors.Is(err, audio.ErrTooLarge) || errors.As(err, &tooBig) {
		httpx.WriteError(w, http.StatusRequestEntityTooLarge, "audio is too large")
		return
	}
	slog.Warn("upload failed", "error", err)
	httpx.WriteError(w, http.StatusBadRequest, "upload failed: "+err.Error())
}

// List returns the doctor's appointments newest first. Pass the last item's
// created_at as ?before= for the next page.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	limit := defaultPage
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			httpx.WriteError(w, http.StatusBadRequest, "limit must be a positive number")
			return
		}
		limit = min(n, maxPage)
	}
	var before time.Time
	if raw := r.URL.Query().Get("before"); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "before must be an RFC 3339 time")
			return
		}
		before = t
	}

	list, err := h.db.ListAppointments(r.Context(), user.ID, before, limit)
	if err != nil {
		slog.Error("list appointments", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	items := make([]summaryView, len(list))
	for i, a := range list {
		items[i] = summary(a)
	}
	resp := map[string]any{"items": items}
	if len(list) == limit {
		resp["next_before"] = list[len(list)-1].CreatedAt.Format(time.RFC3339Nano)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	d := detail(a)
	// A failure to look up the review only costs the marker.
	if rv, err := h.db.LatestReview(r.Context(), a.ID); err == nil {
		d.Review = makeReviewBadge(rv, review.CardHash(a.Card))
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.Error("get review for appointment", "id", a.ID, "error", err)
	}
	httpx.WriteJSON(w, http.StatusOK, d)
}

// SaveCard stores the doctor's edits. The model's version stays in the database.
func (h *Handler) SaveCard(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if len(a.Card) == 0 {
		httpx.WriteError(w, http.StatusConflict, "the card is not ready yet")
		return
	}
	var edit card.Edit
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&edit); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must be a card")
		return
	}
	base, err := card.Decode(a.Card)
	if err != nil {
		slog.Error("decode stored card", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	edited, ok := card.ApplyEdit(base, edit, phraseCount(a.Transcript))
	if !ok {
		httpx.WriteError(w, http.StatusConflict, "unknown card template")
		return
	}
	raw, err := json.Marshal(edited)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	if err := h.db.SaveCardEdit(r.Context(), a.ID, user.ID, raw, httpx.ClientIP(r)); err != nil {
		slog.Error("save card", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, json.RawMessage(raw))
}

// Regenerate makes the card again, for when the LLM failed or the doctor wants
// a fresh draft. It replaces the doctor's edits.
func (h *Handler) Regenerate(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if !h.worker.CardsEnabled() {
		httpx.WriteError(w, http.StatusConflict, jobs.CardsDisabled)
		return
	}
	user, _ := auth.UserFrom(r.Context())
	err := h.db.RestartCard(r.Context(), a.ID, user.ID, jobs.ProgressWritingCard)
	if errors.Is(err, store.ErrNotFound) {
		httpx.WriteError(w, http.StatusConflict, "only a finished appointment with a transcript can get a new card")
		return
	}
	if err != nil {
		slog.Error("regenerate card", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.audit(r, user, "card_regenerate", a.ID, nil)
	h.worker.NotifyCards()
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"id": a.ID})
}

// Audio sends the player to a temporary S3 link: the bytes never pass through
// this server, and S3 answers Range requests itself.
func (h *Handler) Audio(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if a.Status == store.StatusUploading {
		httpx.WriteError(w, http.StatusNotFound, "audio is not uploaded yet")
		return
	}
	link, err := h.audio.PresignGet(r.Context(), a.AudioKey, h.AudioURLTTL, a.Filename, audio.ContentType(a.AudioKey))
	if err != nil {
		slog.Error("presign audio", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	h.audit(r, user, "audio_access", a.ID, nil)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, link, http.StatusFound)
}

// findUploading is find for the upload endpoints: the appointment must still be uploading.
func (h *Handler) findUploading(w http.ResponseWriter, r *http.Request) (store.Appointment, bool) {
	a, ok := h.find(w, r)
	if !ok {
		return a, false
	}
	if a.Status != store.StatusUploading {
		httpx.WriteError(w, http.StatusConflict, "the upload is already finished or cancelled")
		return a, false
	}
	return a, true
}

// UploadParts hands out presigned URLs the client PUTs parts to.
func (h *Handler) UploadParts(w http.ResponseWriter, r *http.Request) {
	a, ok := h.findUploading(w, r)
	if !ok {
		return
	}
	var req struct {
		PartNumbers []int32 `json:"part_numbers"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil ||
		len(req.PartNumbers) == 0 || len(req.PartNumbers) > maxPartsPerRequest {
		httpx.WriteError(w, http.StatusBadRequest, "part_numbers must list 1 to 100 parts")
		return
	}
	count := int32(h.partCount(a.AudioBytes))
	for _, n := range req.PartNumbers {
		if n < 1 || n > count {
			httpx.WriteError(w, http.StatusBadRequest, "part number out of range")
			return
		}
	}
	user, _ := auth.UserFrom(r.Context())
	if err := h.db.TouchUpload(r.Context(), a.ID, user.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("touch upload", "id", a.ID, "error", err)
	}

	type partURL struct {
		PartNumber int32  `json:"part_number"`
		URL        string `json:"url"`
	}
	urls := make([]partURL, 0, len(req.PartNumbers))
	for _, n := range req.PartNumbers {
		link, err := h.audio.PresignPart(r.Context(), a.AudioKey, a.UploadID, n, h.PartURLTTL)
		if err != nil {
			slog.Error("presign part", "id", a.ID, "part", n, "error", err)
			httpx.WriteError(w, http.StatusBadGateway, "storage is unavailable")
			return
		}
		urls = append(urls, partURL{PartNumber: n, URL: link})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"urls":       urls,
		"expires_at": time.Now().Add(h.PartURLTTL).UTC().Format(time.RFC3339),
	})
}

// UploadState says which parts S3 already has, so a client can resume.
func (h *Handler) UploadState(w http.ResponseWriter, r *http.Request) {
	a, ok := h.findUploading(w, r)
	if !ok {
		return
	}
	parts, err := h.audio.ListParts(r.Context(), a.AudioKey, a.UploadID)
	if errors.Is(err, audio.ErrNoUpload) {
		httpx.WriteError(w, http.StatusConflict, "the upload no longer exists")
		return
	}
	if err != nil {
		slog.Error("list parts", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "storage is unavailable")
		return
	}
	type partView struct {
		PartNumber int32  `json:"part_number"`
		ETag       string `json:"etag"`
		Size       int64  `json:"size"`
	}
	views := make([]partView, len(parts))
	for i, p := range parts {
		views[i] = partView{PartNumber: p.Number, ETag: p.ETag, Size: p.Size}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"part_size":  h.PartSize,
		"part_count": h.partCount(a.AudioBytes),
		"parts":      views,
	})
}

// UploadComplete stitches the parts together, checks the size and queues the
// appointment. Calling it again after success is harmless.
func (h *Handler) UploadComplete(w http.ResponseWriter, r *http.Request) {
	a, ok := h.find(w, r)
	if !ok {
		return
	}
	if a.Status != store.StatusUploading {
		httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"id": a.ID})
		return
	}
	var req struct {
		Parts []struct {
			PartNumber int32  `json:"part_number"`
			ETag       string `json:"etag"`
		} `json:"parts"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "body must list the uploaded parts")
		return
	}
	count := h.partCount(a.AudioBytes)
	seen := make(map[int32]bool, len(req.Parts))
	parts := make([]audio.Part, 0, len(req.Parts))
	for _, p := range req.Parts {
		if p.PartNumber < 1 || int(p.PartNumber) > count || seen[p.PartNumber] || p.ETag == "" {
			httpx.WriteError(w, http.StatusBadRequest, "parts must be unique, numbered from 1, with an etag")
			return
		}
		seen[p.PartNumber] = true
		parts = append(parts, audio.Part{Number: p.PartNumber, ETag: p.ETag})
	}
	if len(parts) != count {
		httpx.WriteError(w, http.StatusBadRequest, "not every part is listed")
		return
	}

	ctx := r.Context()
	err := h.audio.CompleteUpload(ctx, a.AudioKey, a.UploadID, parts)
	switch {
	case errors.Is(err, audio.ErrNoUpload):
		// A retry after S3 finished but our answer was lost: the object may be there already.
	case err != nil:
		slog.Warn("complete upload", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "could not complete the upload")
		return
	}

	size, err := h.audio.Size(ctx, a.AudioKey)
	if err != nil && !errors.Is(err, audio.ErrNotFound) {
		slog.Error("head audio", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusBadGateway, "storage is unavailable")
		return
	}
	if err != nil || size != a.AudioBytes {
		slog.Warn("uploaded size mismatch", "id", a.ID, "declared", a.AudioBytes, "stored", size, "error", err)
		bg := context.WithoutCancel(ctx)
		_ = h.audio.Delete(bg, a.AudioKey)
		_ = h.db.DeleteUploading(bg, a.ID, a.UserID)
		httpx.WriteError(w, http.StatusUnprocessableEntity, "the uploaded file does not match its declared size")
		return
	}

	err = h.db.FinishUpload(ctx, a.ID, a.UserID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("finish upload", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err == nil {
		user, _ := auth.UserFrom(ctx)
		h.audit(r, user, "upload_complete", a.ID, map[string]any{"size_bytes": a.AudioBytes})
	}
	h.worker.Notify()
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"id": a.ID})
}

// UploadCancel drops an upload that is not finished.
func (h *Handler) UploadCancel(w http.ResponseWriter, r *http.Request) {
	a, ok := h.findUploading(w, r)
	if !ok {
		return
	}
	if err := h.audio.AbortUpload(r.Context(), a.AudioKey, a.UploadID); err != nil && !errors.Is(err, audio.ErrNoUpload) {
		// The sweeper and the bucket's lifecycle rule clean up what is left.
		slog.Warn("abort upload", "id", a.ID, "error", err)
	}
	if err := h.db.DeleteUploading(r.Context(), a.ID, a.UserID); err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("delete upload", "id", a.ID, "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) find(w http.ResponseWriter, r *http.Request) (store.Appointment, bool) {
	user, _ := auth.UserFrom(r.Context())
	a, err := h.db.Appointment(r.Context(), chi.URLParam(r, "id"), user.ID)
	if errors.Is(err, store.ErrNotFound) {
		httpx.WriteError(w, http.StatusNotFound, "appointment not found")
		return store.Appointment{}, false
	}
	if err != nil {
		slog.Error("get appointment", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal error")
		return store.Appointment{}, false
	}
	return a, true
}

// audit records who did what to an appointment. A failure is logged: the
// request itself has already done its work.
func (h *Handler) audit(r *http.Request, user store.User, action, appointmentID string, details any) {
	err := h.db.Audit(context.WithoutCancel(r.Context()), store.Event{
		ClinicID: user.ClinicID, UserID: user.ID, Action: action,
		EntityType: "appointment", EntityID: appointmentID, IP: httpx.ClientIP(r), Details: details,
	})
	if err != nil {
		slog.Error("audit", "action", action, "id", appointmentID, "error", err)
	}
}

// extendDeadline lifts the server-wide deadline for one long request. It only
// works if every middleware's ResponseWriter wrapper implements Unwrap, so a
// failure is logged rather than left to show up as cut-off uploads.
func extendDeadline(set func(time.Time) error, d time.Duration) {
	if err := set(time.Now().Add(d)); err != nil {
		slog.Warn("cannot extend request deadline; long uploads and downloads may be cut off", "error", err)
	}
}

var extPattern = regexp.MustCompile(`^\.[a-z0-9]{1,5}$`)

// safeExt keeps the extension for the player's sake, but only a plain one.
func safeExt(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if extPattern.MatchString(ext) {
		return ext
	}
	return ".audio"
}

func phraseCount(transcript json.RawMessage) int {
	var t struct {
		Phrases []json.RawMessage `json:"phrases"`
	}
	_ = json.Unmarshal(transcript, &t)
	return len(t.Phrases)
}
