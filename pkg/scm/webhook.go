package scm

type Webhook struct {
	RepositorySlug     string
	RepositoryCloneURL string
	PRNumber           int
	FullCommand        string
	TriggeringUser     string
	CommitSHA          string
	CommentID          int
	ExtraData          map[string]any
}
