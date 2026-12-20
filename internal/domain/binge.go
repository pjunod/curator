package domain

import "time"

// BingePlan is one show's binge plan (ADR 0033): a standing approval to keep
// a small window of the show ahead of a named group of Cinema people.
//
// MediaItemID is 0 while a plan Cinema started for a show Curator does not
// have waits for approval; TmdbID names the show until then.
type BingePlan struct {
	ID                   int64     `json:"id"`
	MediaItemID          int64     `json:"mediaItemId"`
	TmdbID               int64     `json:"tmdbId"`
	Title                string    `json:"title"`
	State                string    `json:"state"`
	Waiting              string    `json:"waiting"`
	WaitingFor           []string  `json:"waitingFor,omitempty"`
	Issuer               string    `json:"issuer"`
	ConnectionGeneration int64     `json:"connectionGeneration"`
	RequesterUserID      string    `json:"requesterUserId"`
	RequesterName        string    `json:"requesterName"`
	Invitations          int       `json:"invitations"`
	InvitationsUsed      int       `json:"invitationsUsed"`
	RootFolderID         int64     `json:"rootFolderId"`
	ProfileID            int64     `json:"profileId"`
	Lookahead            int       `json:"lookahead"`
	KeepAfter            int       `json:"keepAfter"`
	WaitPlaybackSecs     int64     `json:"waitPlaybackSecs"`
	WaitMarkSecs         int64     `json:"waitMarkSecs"`
	PauseDays            int       `json:"pauseDays"`
	SkipDays             int       `json:"skipDays"`
	BudgetBytes          int64     `json:"budgetBytes"`
	ApprovedBy           string    `json:"approvedBy,omitempty"`
	ApprovedAt           time.Time `json:"approvedAt"`
	DormantSince         time.Time `json:"dormantSince"`
	DormantPrompt        bool      `json:"dormantPrompt"`
	// AcceptedAt: when a member was first active; zero until someone is, and
	// zero again once an open plan's last member leaves (no dormancy clock
	// runs while it waits for a join).
	AcceptedAt time.Time `json:"acceptedAt"`
	// AddedShow: approval added the show to the library for this plan.
	AddedShow bool      `json:"addedShow"`
	EndedAt   time.Time `json:"endedAt"`
	EndReason string    `json:"endReason,omitempty"`
	// EndedBy is the Cinema user id that sent binge_end (the requester or
	// a Cinema admin); empty for the owner and automatic ends.
	EndedBy        string `json:"endedBy,omitempty"`
	DeclinedReason string `json:"declinedReason,omitempty"`
	// OpenJoin: the owner turned binge on for the show (ADR 0033 §2, §11).
	// The plan has no requester, any user of its Cinema joins at once, and
	// it is not ended for having no members.
	OpenJoin  bool      `json:"openJoin"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// BingeMember is one Cinema identity in a plan (ADR 0033 §2). The display
// name never matches anything.
type BingeMember struct {
	ID          int64  `json:"id"`
	PlanID      int64  `json:"planId"`
	Issuer      string `json:"-"`
	UserID      string `json:"userId"`
	Name        string `json:"name"`
	FromSeason  int    `json:"fromSeason"`
	FromEpisode int    `json:"fromEpisode"`
	// pending | active | paused | left | declined
	State string `json:"state"`
	// requester | invitation | approved | request (a pending join)
	JoinedBy   string `json:"joinedBy"`
	Invitation string `json:"-"`
	// The pause clock (§4).
	LastActivity     time.Time     `json:"lastActivity"`
	ClockAccumulated time.Duration `json:"-"`
	ClockTicked      time.Time     `json:"-"`
	JoinedAt         time.Time     `json:"joinedAt"`
	PausedAt         time.Time     `json:"pausedAt"`
	LeftAt           time.Time     `json:"leftAt"`
}

// BingeHold is a non-member's playback of one plan episode, by an opaque
// reference (ADR 0033 §5).
type BingeHold struct {
	PlanID   int64
	Ref      string
	Season   int
	Episode  int
	Finished bool
	LastAt   time.Time
}

// BingeSyncEntry is one member's part of a binge_sync snapshot (§10).
// Episode lists are [season, episode] pairs.
type BingeSyncEntry struct {
	UserID      string
	Seq         int64
	FromSeason  int
	FromEpisode int
	Watched     [][2]int
	Skipped     [][2]int
	InProgress  [][2]int
	ReceivedAt  time.Time
}
