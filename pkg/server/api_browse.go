package server

import (
	"archive/zip"
	"cmp"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	json "github.com/bytedance/sonic"

	"github.com/go-chi/chi/v5"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/manager"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// BrowseEntry represents a file or folder in the browse view
type BrowseEntry struct {
	Infohash     string `json:"infohash,omitempty"`
	Name         string `json:"name"`
	Path         string `json:"path"`
	Size         int64  `json:"size"`
	ModTime      string `json:"mod_time"`
	IsDir        bool   `json:"is_dir"`
	InfoHash     string `json:"info_hash,omitempty"`  // For torrent folders
	CanDelete    bool   `json:"can_delete,omitempty"` // Whether this can be deleted
	ActiveDebrid string `json:"active_debrid"`
	Kind         string `json:"kind,omitempty"`
}

// BrowseResponse is the response for browse requests
type BrowseResponse struct {
	Entries     []BrowseEntry `json:"entries"`
	Total       int           `json:"total"`
	Page        int           `json:"page"`
	Limit       int           `json:"limit"`
	TotalPages  int           `json:"total_pages"`
	CurrentDir  string        `json:"current_dir"`
	ParentDir   string        `json:"parent_dir,omitempty"`
	CurrentKind string        `json:"current_kind,omitempty"`
}

func getBrowseSortParams(r *http.Request) (string, string) {
	sortBy := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sort_by")))
	sortOrder := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sort_order")))

	switch sortBy {
	case "name", "size", "mod_time", "active_debrid":
	default:
		sortBy = "name"
	}

	if sortOrder != "desc" {
		sortOrder = "asc"
	}

	return sortBy, sortOrder
}

func compareInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func sortBrowseEntries(entries []BrowseEntry, sortBy, sortOrder string) {
	sort.SliceStable(entries, func(i, j int) bool {
		// Keep folders above files regardless of sort direction.
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir && !entries[j].IsDir
		}

		cmp := 0
		switch sortBy {
		case "size":
			cmp = compareInt64(entries[i].Size, entries[j].Size)
		case "mod_time":
			cmp = strings.Compare(entries[i].ModTime, entries[j].ModTime)
		case "active_debrid":
			cmp = strings.Compare(strings.ToLower(entries[i].ActiveDebrid), strings.ToLower(entries[j].ActiveDebrid))
		default:
			cmp = strings.Compare(strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name))
		}

		if cmp == 0 {
			cmp = strings.Compare(strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name))
		}
		if cmp == 0 {
			cmp = strings.Compare(entries[i].Path, entries[j].Path)
		}

		if sortOrder == "desc" {
			cmp = -cmp
		}
		return cmp < 0
	})
}

// handleBrowseMount returns subdirectories under a mount (__all__, __bad__, etc.)
func (s *Server) handleBrowseMount(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 50
	}
	sortBy, sortOrder := getBrowseSortParams(r)

	children := s.manager.GetEntries()

	// Convert to browse entries
	entries := make([]BrowseEntry, 0, len(children))
	for _, child := range children {
		entries = append(entries, BrowseEntry{
			Name:         child.Name(),
			Path:         "/" + child.Name(),
			Size:         child.Size(),
			ModTime:      child.ModTime().Format("2006-01-02 15:04:05"),
			IsDir:        child.IsDir(),
			ActiveDebrid: child.ActiveDebrid(),
			Kind:         child.Kind(),
		})
	}
	sortBrowseEntries(entries, sortBy, sortOrder)

	// Apply pagination
	total := len(entries)
	totalPages := (total + limit - 1) / limit
	offset := (page - 1) * limit

	var paginatedEntries []BrowseEntry
	if offset < total {
		end := min(offset+limit, total)
		paginatedEntries = entries[offset:end]
	} else {
		paginatedEntries = []BrowseEntry{}
	}

	utils.JSONResponse(w, BrowseResponse{
		Entries:     paginatedEntries,
		Total:       total,
		Page:        page,
		Limit:       limit,
		TotalPages:  totalPages,
		CurrentDir:  "/",
		CurrentKind: manager.EntryKindSystem,
	}, http.StatusOK)
}

// handleBrowseGroup returns items in a built-in, provider, or virtual folder.
func (s *Server) handleBrowseGroup(w http.ResponseWriter, r *http.Request) {
	group := utils.PathUnescape(chi.URLParam(r, "group"))

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 50
	}
	sortBy, sortOrder := getBrowseSortParams(r)

	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))

	currentInfo, children := s.manager.GetEntryChildren(group)
	if currentInfo == nil {
		http.Error(w, "Group not found", http.StatusNotFound)
		return
	}

	// Convert to browse entries
	entries := make([]BrowseEntry, 0, len(children))
	for _, child := range children {
		// Apply search filter
		if search != "" && !strings.Contains(strings.ToLower(child.Name()), search) {
			continue
		}

		// GetReader torrent info hash for deletion support
		canDelete := false
		if child.IsDir() {
			canDelete = true
		}

		entries = append(entries, BrowseEntry{
			Name:         child.Name(),
			Path:         "/" + group + "/" + child.Name(),
			Size:         child.Size(),
			ModTime:      child.ModTime().Format("2006-01-02 15:04:05"),
			IsDir:        child.IsDir(),
			InfoHash:     child.InfoHash(),
			CanDelete:    canDelete,
			ActiveDebrid: child.ActiveDebrid(),
			Kind:         child.Kind(),
		})
	}
	sortBrowseEntries(entries, sortBy, sortOrder)

	// Apply pagination
	total := len(entries)
	totalPages := (total + limit - 1) / limit
	offset := (page - 1) * limit

	var paginatedEntries []BrowseEntry
	if offset < total {
		end := min(offset+limit, total)
		paginatedEntries = entries[offset:end]
	} else {
		paginatedEntries = []BrowseEntry{}
	}

	utils.JSONResponse(w, BrowseResponse{
		Entries:     paginatedEntries,
		Total:       total,
		Page:        page,
		Limit:       limit,
		TotalPages:  totalPages,
		CurrentDir:  "/" + group,
		ParentDir:   "/",
		CurrentKind: currentInfo.Kind(),
	}, http.StatusOK)
}

// handleBrowseTorrentFiles returns files in a torrent folder
func (s *Server) handleBrowseTorrentFiles(w http.ResponseWriter, r *http.Request) {
	group := utils.PathUnescape(chi.URLParam(r, "group"))
	torrent := utils.PathUnescape(chi.URLParam(r, "torrent"))

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 50
	}
	sortBy, sortOrder := getBrowseSortParams(r)

	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))

	currentInfo, children := s.manager.GetTorrentChildren(torrent)
	if currentInfo == nil {
		http.Error(w, "Torrent not found", http.StatusNotFound)
		return
	}

	// Convert to browse entries
	entries := make([]BrowseEntry, 0, len(children))
	for _, child := range children {
		// Apply search filter
		if search != "" && !strings.Contains(strings.ToLower(child.Name()), search) {
			continue
		}

		pathParts := []string{"/", group}
		pathParts = append(pathParts, torrent, child.Name())

		entries = append(entries, BrowseEntry{
			Name:         child.Name(),
			Path:         filepath.Join(pathParts...),
			Size:         child.Size(),
			ModTime:      child.ModTime().Format("2006-01-02 15:04:05"),
			IsDir:        child.IsDir(),
			InfoHash:     child.InfoHash(),
			ActiveDebrid: child.ActiveDebrid(),
			Kind:         child.Kind(),
		})
	}
	sortBrowseEntries(entries, sortBy, sortOrder)

	// Apply pagination
	total := len(entries)
	totalPages := (total + limit - 1) / limit
	offset := (page - 1) * limit

	var paginatedEntries []BrowseEntry
	if offset < total {
		end := min(offset+limit, total)
		paginatedEntries = entries[offset:end]
	} else {
		paginatedEntries = []BrowseEntry{}
	}

	parentPath := "/" + group

	currentPath := parentPath + "/" + torrent

	response := BrowseResponse{
		Entries:     paginatedEntries,
		Total:       total,
		Page:        page,
		Limit:       limit,
		TotalPages:  totalPages,
		CurrentDir:  currentPath,
		ParentDir:   parentPath,
		CurrentKind: currentInfo.Kind(),
	}

	utils.JSONResponse(w, response, http.StatusOK)
}

// handleDeleteBrowseTorrent deletes a torrent by info hash
func (s *Server) handleDeleteBrowseTorrent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		http.Error(w, "Torrent ID is required", http.StatusBadRequest)
		return
	}

	if err := s.manager.DeleteEntry(id, true); err != nil {
		s.logger.Error().Err(err).Str("id", id).Msg("Failed to delete entry")
		http.Error(w, "Failed to delete entry", http.StatusInternalServerError)
		return
	}

	utils.JSONResponse(w, map[string]any{
		"success": true,
		"message": "Item deleted successfully",
	}, http.StatusOK)
}

// handleBatchDeleteBrowseTorrents deletes multiple torrents
func (s *Server) handleBatchDeleteBrowseTorrents(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}

	if err := json.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}

	if len(req.IDs) == 0 {
		http.Error(w, "No torrent IDs provided", http.StatusBadRequest)
		return
	}

	if err := s.manager.DeleteTorrents(req.IDs, true); err != nil {
		s.logger.Error().Err(err).Msg("Failed to delete torrents")
		http.Error(w, "Failed to delete torrents", http.StatusInternalServerError)
		return
	}

	utils.JSONResponse(w, map[string]any{
		"success": true,
		"message": "Torrents deleted successfully",
		"count":   len(req.IDs),
	}, http.StatusOK)
}

// handleDownloadFile proxies file download for both torrents and NZBs
func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	torrentName := utils.PathUnescape(chi.URLParam(r, "torrent"))
	fileName := utils.PathUnescape(chi.URLParam(r, "file"))

	entry, err := s.manager.GetEntryByName(torrentName, fileName)
	if err != nil || entry == nil {
		http.Error(w, "Torrent not found", http.StatusNotFound)
		return
	}

	file, err := entry.GetFile(fileName)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	etag := fmt.Sprintf("\"%x-%x\"", entry.AddedOn.Unix(), file.Size)
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", entry.AddedOn.UTC().Format(http.TimeFormat))

	w.Header().Set("Content-Type", utils.GetContentType(file.Name))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", file.Name))

	switch entry.Protocol {
	case config.ProtocolTorrent:
		s.handleTorrentDownload(w, r, entry, file)
		return
	case config.ProtocolNZB:
		s.handleUsenetDownload(w, r, torrentName, file)
		return
	default:
		s.logger.Error().Msgf("Unsupported protocol: %s for %s/%s", entry.Protocol, entry.Name, fileName)
		http.Error(w, "Unsupported protocol", http.StatusPreconditionFailed)
		return
	}
}

func (s *Server) handleTorrentDownload(w http.ResponseWriter, r *http.Request, entry *storage.Entry, file *storage.File) {
	// For torrents, get debrid download link and redirect
	link, err := s.manager.GetDownloadLink(r.Context(), entry, file.Name)
	if err != nil || link.Empty() {
		s.logger.Error().Err(err).Str("torrent", entry.Name).Str("file", file.Name).Msg("Failed to get download link")
		http.Error(w, "Could not fetch download link", http.StatusPreconditionFailed)
		return
	}

	w.Header().Set("X-Accel-Redirect", link.DownloadLink)
	w.Header().Set("X-Accel-Buffering", "no")
	http.Redirect(w, r, link.DownloadLink, http.StatusFound)
}

func (s *Server) handleUsenetDownload(w http.ResponseWriter, r *http.Request, entryName string, file *storage.File) {
	w.Header().Set("Content-Type", utils.GetContentType(file.Name))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", file.Name))
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size, 10))

	err := s.manager.Usenet().Download(r.Context(), file.InfoHash, file.Name, w, nil)
	if err != nil && !customerror.IsSilentError(err) {
		s.logger.Error().Err(err).Msg("Download failed")
		// Can't send HTTP error after headers are sent
	}
}

// handleDownloadZip streams library files as one zip. ?files= picks files
// (repeatable); none means the whole item. Files are stored, not compressed,
// since media doesn't shrink and it keeps the server cheap.
func (s *Server) handleDownloadZip(w http.ResponseWriter, r *http.Request) {
	itemName := utils.PathUnescape(chi.URLParam(r, "torrent"))
	item, err := s.manager.GetEntryItem(itemName)
	if err != nil {
		http.Error(w, "Item not found", http.StatusNotFound)
		return
	}

	names := r.URL.Query()["files"]
	if len(names) == 0 {
		for name, f := range item.Files {
			if !f.Deleted {
				names = append(names, name)
			}
		}
		sort.Strings(names)
	}
	files := make([]*storage.File, 0, len(names))
	for _, name := range names {
		f, err := item.GetFile(name)
		if err != nil {
			http.Error(w, fmt.Sprintf("File %s not found", name), http.StatusNotFound)
			return
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		http.Error(w, "Nothing to download", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", itemName+".zip"))
	zw := zip.NewWriter(w)
	for _, f := range files {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: itemName + "/" + filepath.Base(f.Name), Method: zip.Store})
		if err == nil {
			err = s.manager.WriteFile(r.Context(), f, fw)
		}
		if err != nil {
			// Headers are already sent; dropping the stream leaves the browser with a failed download.
			if !customerror.IsSilentError(err) {
				s.logger.Error().Err(err).Str("item", itemName).Str("file", f.Name).Msg("Zip download failed")
			}
			return
		}
	}
	if err := zw.Close(); err != nil {
		s.logger.Error().Err(err).Str("item", itemName).Msg("Zip download failed")
	}
}

type copyRequest struct {
	Folder string `json:"folder"`
	Items  []struct {
		Name  string   `json:"name"`
		Files []string `json:"files"` // empty means the whole item
	} `json:"items"`
}

// handleCopyToFolder downloads library items to a folder on this device.
func (s *Server) handleCopyToFolder(w http.ResponseWriter, r *http.Request) {
	var req copyRequest
	if err := json.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	folder := cmp.Or(strings.TrimSpace(req.Folder), config.Get().DownloadFolder)
	if len(req.Items) == 0 {
		s.sendJSONError(w, "nothing selected", http.StatusBadRequest)
		return
	}

	started := make([]*manager.CopyTransfer, 0, len(req.Items))
	var errs []string
	for _, item := range req.Items {
		t, err := s.manager.CopyToFolder(item.Name, item.Files, folder)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", item.Name, err))
			continue
		}
		started = append(started, t)
	}
	status := http.StatusOK
	if len(started) == 0 {
		status = http.StatusBadRequest
	}
	utils.JSONResponse(w, map[string]any{"started": started, "errors": errs}, status)
}

func (s *Server) handleCopyTransfers(w http.ResponseWriter, r *http.Request) {
	utils.JSONResponse(w, s.manager.CopyTransfers(), http.StatusOK)
}

// handleDownloadSpeedLimit changes download_speed_limit, which running downloads pick up right away.
func (s *Server) handleDownloadSpeedLimit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Limit string `json:"limit"`
	}
	if err := json.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	limit := strings.TrimSpace(req.Limit)
	if limit != "" {
		if _, err := config.ParseSize(limit); err != nil {
			s.sendJSONError(w, "invalid speed, use a value like 20MB", http.StatusBadRequest)
			return
		}
	}
	if _, err := config.Update(func(c *config.Config) error { c.DownloadSpeedLimit = limit; return nil }); err != nil {
		s.sendJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	utils.JSONResponse(w, map[string]string{"limit": limit}, http.StatusOK)
}

func (s *Server) handleDeviceQueue(w http.ResponseWriter, r *http.Request) {
	utils.JSONResponse(w, s.manager.DeviceQueue(), http.StatusOK)
}

// handleDeviceQueueAction pauses, resumes or moves a download to this device.
func (s *Server) handleDeviceQueueAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}
	if err := json.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil || req.Key == "" {
		s.sendJSONError(w, "key is required", http.StatusBadRequest)
		return
	}
	if !s.manager.DeviceQueueAction(req.Key, chi.URLParam(r, "action")) {
		s.sendJSONError(w, "download not found or unknown action", http.StatusNotFound)
		return
	}
	utils.JSONResponse(w, s.manager.DeviceQueue(), http.StatusOK)
}
