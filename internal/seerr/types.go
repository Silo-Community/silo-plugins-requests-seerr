package seerr

// Overseerr Permission bit values (server/lib/permissions.ts).
const (
	PermRequest       = 32
	PermAutoApprove   = 128
	PermRequest4K     = 1024
	PermAutoApprove4K = 32768 // AUTO_APPROVE_4K (verified against Overseerr server/lib/permissions.ts)
)

// CreateRequestBody is the POST /api/v1/request body. UserID is set when
// attributing the request to a mapped Seerr user.
//
// ServerID is set only when the connection (or a Silo route's override) picks
// a Radarr/Sonarr server; nil leaves Seerr to use its default server for the
// tier. It is a pointer because Seerr numbers servers from 0. profileId and
// rootFolder are not sent: Seerr applies the chosen server's own defaults.
type CreateRequestBody struct {
	MediaType string `json:"mediaType"` // "movie" | "tv"
	MediaID   int    `json:"mediaId"`   // TMDB id
	Is4K      bool   `json:"is4k"`
	Seasons   any    `json:"seasons,omitempty"` // tv: the season numbers, or "all"; omitted for movie
	UserID    int    `json:"userId,omitempty"`
	ServerID  *int   `json:"serverId,omitempty"`
}

// MediaInfo is the nested media record on a MediaRequest. Seerr tracks the HD
// and 4K tiers on the one record: Status and DownloadStatus for HD, Status4K
// and DownloadStatus4K for 4K. It attaches the download lists when it loads
// the media, from what its Download Sync job last read from the Radarr/Sonarr
// queues.
type MediaInfo struct {
	Status           int            `json:"status"`   // MediaStatus
	Status4K         int            `json:"status4k"` // MediaStatus
	TMDBID           int            `json:"tmdbId"`
	MediaType        string         `json:"mediaType"`
	DownloadStatus   []DownloadItem `json:"downloadStatus"`
	DownloadStatus4K []DownloadItem `json:"downloadStatus4k"`
	// Seasons is a series' per-season availability; empty for movies.
	Seasons []SeasonStatus `json:"seasons"`
}

// SeasonStatus is one season of a series media record, with a MediaStatus per
// quality tier.
type SeasonStatus struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int `json:"status"`
	Status4K     int `json:"status4k"`
}

// RequestSeason is one season a Seerr request asked for.
type RequestSeason struct {
	SeasonNumber int `json:"seasonNumber"`
}

// DownloadItem is one Radarr/Sonarr queue item as Seerr's download tracker
// keeps it (server/lib/downloadtracker.ts DownloadingItem). Sonarr lists a
// season pack once per episode, each item carrying the whole pack's size.
type DownloadItem struct {
	Size     float64 `json:"size"`
	SizeLeft float64 `json:"sizeLeft"`
	Status   string  `json:"status"` // the *arr queue status
	// EstimatedCompletionTime is a JavaScript Date built from the *arr value:
	// null when the queue item omitted it, the Unix epoch when it sent null.
	// Kept as a string so an unparseable value loses the ETA, not the status.
	EstimatedCompletionTime string `json:"estimatedCompletionTime"`
	DownloadID              string `json:"downloadId"`
	// Title is the release title. It only tells apart downloads that have no
	// DownloadID yet, and is never sent to the host.
	Title string `json:"title"`
	// Episode is set by Sonarr items; it tells which season a download is for.
	Episode *struct {
		SeasonNumber int `json:"seasonNumber"`
	} `json:"episode"`
}

// MediaRequest is the Seerr request object returned by create/get/list.
type MediaRequest struct {
	ID     int       `json:"id"`
	Status int       `json:"status"` // MediaRequestStatus
	Is4K   bool      `json:"is4k"`
	Media  MediaInfo `json:"media"`
	// Seasons lists the seasons a tv request asked for.
	Seasons []RequestSeason `json:"seasons"`

	// A missing/null serverId means Seerr chose its default at submission.
	// It cannot confirm a later explicit server selection, including server 0.
	ServerID *int `json:"serverId"`
}

// MediaStatus returns the media's status for this request's tier. A 4K-only
// request leaves the HD status Unknown, and the HD tier can be available while
// the 4K download is still running.
func (r *MediaRequest) MediaStatus() int {
	if r.Is4K {
		return r.Media.Status4K
	}
	return r.Media.Status
}

// Downloads returns the media's download list for this request's tier.
func (r *MediaRequest) Downloads() []DownloadItem {
	if r.Is4K {
		return r.Media.DownloadStatus4K
	}
	return r.Media.DownloadStatus
}

// MediaStatusForSeasons is MediaStatus narrowed to the given seasons of a
// series, so a request for season 3 is not held at Partially Available by
// seasons nobody asked for. Seasons Seerr left out of this request (specials
// when Seerr has them disabled) are ignored. With no seasons, or when Seerr
// sent no per-season statuses, it is MediaStatus. A season Seerr does not list
// counts as Unknown.
func (r *MediaRequest) MediaStatusForSeasons(seasons []int) int {
	seasons = r.acceptedSeasons(seasons)
	if len(seasons) == 0 || len(r.Media.Seasons) == 0 {
		return r.MediaStatus()
	}
	byNumber := make(map[int]int, len(r.Media.Seasons))
	for _, s := range r.Media.Seasons {
		if r.Is4K {
			byNumber[s.SeasonNumber] = s.Status4K
		} else {
			byNumber[s.SeasonNumber] = s.Status
		}
	}
	available, started, pending := 0, false, false
	for _, n := range seasons {
		switch byNumber[n] {
		case MediaStatusAvailable:
			available++
			started = true
		case MediaStatusPartiallyAvailable, MediaStatusProcessing:
			started = true
		case MediaStatusPending:
			pending = true
		}
	}
	switch {
	case available == len(seasons):
		return MediaStatusAvailable
	case available > 0:
		return MediaStatusPartiallyAvailable
	case started:
		return MediaStatusProcessing
	case pending:
		return MediaStatusPending
	default:
		return MediaStatusUnknown
	}
}

// acceptedSeasons keeps the seasons this Seerr request lists. When Seerr sent
// no season list, or none of them overlap, the seasons are kept as given.
func (r *MediaRequest) acceptedSeasons(seasons []int) []int {
	if len(seasons) == 0 || len(r.Seasons) == 0 {
		return seasons
	}
	listed := make(map[int]bool, len(r.Seasons))
	for _, rs := range r.Seasons {
		listed[rs.SeasonNumber] = true
	}
	var out []int
	for _, n := range seasons {
		if listed[n] {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return seasons
	}
	return out
}

// DownloadsForSeasons is Downloads without the items Sonarr tags with another
// season. Items without an episode (movies, or a queue entry Seerr could not
// match) are kept.
func (r *MediaRequest) DownloadsForSeasons(seasons []int) []DownloadItem {
	all := r.Downloads()
	if len(seasons) == 0 {
		return all
	}
	want := make(map[int]bool, len(seasons))
	for _, n := range seasons {
		want[n] = true
	}
	var out []DownloadItem
	for _, d := range all {
		if d.Episode == nil || want[d.Episode.SeasonNumber] {
			out = append(out, d)
		}
	}
	return out
}

// CoversAnySeason reports whether the request asked for at least one of the
// given seasons. A request whose season list Seerr did not send is assumed to
// cover them, as before seasons were tracked.
func (r *MediaRequest) CoversAnySeason(seasons []int) bool {
	if len(seasons) == 0 || len(r.Seasons) == 0 {
		return true
	}
	for _, rs := range r.Seasons {
		for _, n := range seasons {
			if rs.SeasonNumber == n {
				return true
			}
		}
	}
	return false
}

// requestPage is the GET /api/v1/request list envelope.
type requestPage struct {
	Results []MediaRequest `json:"results"`
}

// User is a Seerr account (GET/POST /api/v1/user).
type User struct {
	ID          int    `json:"id"`
	Email       string `json:"email"`
	Permissions int    `json:"permissions"`
}

type userPage struct {
	Results []User `json:"results"`
}

// MediaRequestStatus values (Overseerr server/constants/media.ts).
const (
	StatusRequestPending   = 1
	StatusRequestApproved  = 2
	StatusRequestDeclined  = 3
	StatusRequestFailed    = 4
	StatusRequestCompleted = 5
)

// MediaStatus values (Overseerr server/constants/media.ts).
const (
	MediaStatusUnknown            = 1
	MediaStatusPending            = 2
	MediaStatusProcessing         = 3
	MediaStatusPartiallyAvailable = 4
	MediaStatusAvailable          = 5
	MediaStatusDeleted            = 6
)

// MapStatus maps a Seerr request's status and its tier's media status
// (MediaRequest.MediaStatus) onto Silo's target status vocabulary. Order
// matters: terminal request failures win, then availability, then in-progress,
// else queued.
func MapStatus(requestStatus, mediaStatus int) string {
	switch {
	case requestStatus == StatusRequestDeclined || requestStatus == StatusRequestFailed:
		return "failed"
	case requestStatus == StatusRequestCompleted || mediaStatus == MediaStatusAvailable:
		return "completed"
	case mediaStatus == MediaStatusProcessing || mediaStatus == MediaStatusPartiallyAvailable:
		return "downloading"
	default:
		return "queued"
	}
}
