package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const submissionTimeFormat = "02 Jan 2006 · 15:04 UTC"
const submissionSelect = `SELECT s.id,s.member_id,COALESCE(m.name,''),s.payload,s.status,s.admin_note,s.published_slug,s.created,s.updated,s.reviewed FROM content_submissions s LEFT JOIN members m ON m.id=s.member_id `

type contentSubmission struct {
	ID            int64
	MemberID      int64
	MemberName    string
	Status        string
	AdminNote     string
	PublishedSlug string
	Created       string
	Updated       string
	Reviewed      string
	Item          catalogItem
}

func (s contentSubmission) Title() string {
	if title := strings.TrimSpace(s.Item.Title.EN); title != "" {
		return title
	}
	if title := strings.TrimSpace(s.Item.Title.AR); title != "" {
		return title
	}
	return "Untitled article"
}
func (s contentSubmission) StatusLabel() string {
	switch s.Status {
	case "approved":
		return "Approved"
	case "rejected":
		return "Rejected"
	case "revision_requested":
		return "Revision requested"
	default:
		return "Pending review"
	}
}
func (s contentSubmission) Reviewable() bool {
	return s.Status == "pending" || s.Status == "revision_requested"
}
func (s contentSubmission) Editable() bool { return s.Reviewable() }
func (s contentSubmission) Deletable() bool {
	return s.Status != "approved"
}
func (s contentSubmission) PublicURL() string {
	if s.PublishedSlug == "" {
		return ""
	}
	lang := "en"
	if strings.TrimSpace(s.Item.Title.EN) == "" && strings.TrimSpace(s.Item.Title.AR) != "" {
		lang = "ar"
	}
	return "/" + lang + "/articles/" + s.PublishedSlug
}

func initSubmissions(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS content_submissions(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		member_id INTEGER NOT NULL REFERENCES members(id),
		payload TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		admin_note TEXT NOT NULL DEFAULT '',
		reviewer_id INTEGER,
		published_slug TEXT NOT NULL DEFAULT '',
		created TEXT NOT NULL,
		updated TEXT NOT NULL,
		reviewed TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS content_submissions_member ON content_submissions(member_id,id);
	CREATE INDEX IF NOT EXISTS content_submissions_status ON content_submissions(status,id);`)
	return err
}

func scanSubmission(row interface{ Scan(...any) error }) (contentSubmission, error) {
	var s contentSubmission
	var payload string
	if err := row.Scan(&s.ID, &s.MemberID, &s.MemberName, &payload, &s.Status, &s.AdminNote, &s.PublishedSlug, &s.Created, &s.Updated, &s.Reviewed); err != nil {
		return s, err
	}
	if err := json.Unmarshal([]byte(payload), &s.Item); err != nil {
		return s, err
	}
	return s, nil
}

func (c *Community) memberSubmissions(memberID int64) ([]contentSubmission, error) {
	rows, err := c.db.Query(submissionSelect+"WHERE s.member_id=? ORDER BY s.id DESC LIMIT 100", memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contentSubmission
	for rows.Next() {
		s, err := scanSubmission(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (c *Community) adminSubmissions() ([]contentSubmission, error) {
	rows, err := c.db.Query(submissionSelect + "ORDER BY CASE s.status WHEN 'pending' THEN 0 WHEN 'revision_requested' THEN 1 ELSE 2 END, s.id DESC LIMIT 200")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contentSubmission
	for rows.Next() {
		s, err := scanSubmission(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (c *Community) submissionForMember(id, memberID int64) (contentSubmission, error) {
	return scanSubmission(c.db.QueryRow(submissionSelect+"WHERE s.id=? AND s.member_id=?", id, memberID))
}

func (c *Community) submissionByID(id int64) (contentSubmission, error) {
	return scanSubmission(c.db.QueryRow(submissionSelect+"WHERE s.id=?", id))
}

func (c *Community) loadContributions(r *http.Request, p *communityPage) error {
	p.Saved = r.URL.Query().Get("saved") == "1"
	if p.User == nil {
		return nil
	}
	var err error
	p.LibraryTopics, err = c.libraryTopics()
	if err != nil {
		return err
	}
	if p.Error == "" {
		if r.URL.Query().Get("new") != "" {
			p.EditorMode = "new"
			p.ContentLanguage = "en"
			p.Editor = catalogItem{Kind: "article", Topic: "aqeedah"}
		} else if edit := r.URL.Query().Get("edit"); edit != "" {
			id, parseErr := strconv.ParseInt(edit, 10, 64)
			if parseErr != nil || id <= 0 {
				return sql.ErrNoRows
			}
			sub, err := c.submissionForMember(id, p.User.ID)
			if err != nil {
				return err
			}
			if !sub.Editable() {
				return sql.ErrNoRows
			}
			p.EditorMode = "edit"
			p.SubmissionID = id
			p.Editor = sub.Item
			p.ContentLanguage = contentLanguageFor(sub.Item)
		}
	}
	if p.EditorMode != "" {
		if len(p.Editor.Sections) == 0 {
			p.Editor.Sections = []catalogSection{{}}
		}
		return nil
	}
	p.Submissions, err = c.memberSubmissions(p.User.ID)
	return err
}

func (c *Community) saveSubmission(w http.ResponseWriter, r *http.Request, p *communityPage) error {
	if p.User == nil {
		return errors.New("Please sign in to submit an article.")
	}
	action := r.PostForm.Get("action")
	if action == "submission-delete" {
		if r.PostForm.Get("confirm") != "yes" {
			return errors.New("Select the confirmation checkbox before deleting.")
		}
		id, err := strconv.ParseInt(strings.TrimSpace(r.PostForm.Get("id")), 10, 64)
		if err != nil || id <= 0 {
			return errors.New("Submission not found.")
		}
		result, err := c.db.Exec("DELETE FROM content_submissions WHERE id=? AND member_id=? AND status IN ('pending','revision_requested','rejected')", id, p.User.ID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return errors.New("Submission not found or can no longer be deleted.")
		}
		http.Redirect(w, r, "/community/contributions?saved=1", http.StatusSeeOther)
		return nil
	}
	if action != "submission-save" {
		return errors.New("Unknown action.")
	}
	item := parseCatalogItemFields(r)
	item.Kind = "article"
	item.Slug = ""
	item.AuthorScholar = ""
	item.Featured = false
	item.Beginner = false
	item.Difficulty = ""
	item.Steps = nil
	item.Image = "serene-courtyard.png"
	if item.Author == "" {
		item.Author = p.User.Name
	}
	item.Sections = parseArticleSections(r)

	var id int64
	if raw := strings.TrimSpace(r.PostForm.Get("id")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed <= 0 {
			return errors.New("Submission not found.")
		}
		id = parsed
	}
	defer func() {
		p.Editor = item
		p.SubmissionID = id
		p.EditorMode = "new"
		if id > 0 {
			p.EditorMode = "edit"
		}
		p.ContentLanguage = r.FormValue("language")
		if p.ContentLanguage == "" {
			p.ContentLanguage = "both"
		}
	}()

	if err := validateCatalogContent(c, &item); err != nil {
		return err
	}
	b, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if len(b) > 100000 {
		return errors.New("Please keep content below 100 KB.")
	}
	now := time.Now().UTC().Format(submissionTimeFormat)
	if id > 0 {
		result, err := c.db.Exec("UPDATE content_submissions SET payload=?,status='pending',admin_note='',reviewer_id=NULL,published_slug='',updated=?,reviewed='' WHERE id=? AND member_id=? AND status IN ('pending','revision_requested')", string(b), now, id, p.User.ID)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return errors.New("Submission not found or can no longer be edited.")
		}
	} else {
		if _, err := c.db.Exec("INSERT INTO content_submissions(member_id,payload,status,created,updated) VALUES(?,?,'pending',?,?)", p.User.ID, string(b), now, now); err != nil {
			return err
		}
	}
	http.Redirect(w, r, "/community/contributions?saved=1", http.StatusSeeOther)
	return nil
}

func (c *Community) manageSubmission(w http.ResponseWriter, r *http.Request, p *communityPage) error {
	if p.User == nil || !p.User.Admin || !localAdminRequest(r) {
		return errors.New("Local administrator access required.")
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PostForm.Get("id")), 10, 64)
	if err != nil || id <= 0 {
		return errors.New("Invalid submission.")
	}
	note := strings.TrimSpace(r.PostForm.Get("note"))
	if len([]rune(note)) > 2000 {
		return errors.New("Keep the reviewer note under 2,000 characters.")
	}
	switch r.PostForm.Get("action") {
	case "submission-approve":
		if err := c.approveSubmission(id, p.User.ID, note); err != nil {
			return err
		}
	case "submission-revision", "submission-reject":
		if note == "" {
			return errors.New("Add a note explaining the decision.")
		}
		status := "revision_requested"
		if r.PostForm.Get("action") == "submission-reject" {
			status = "rejected"
		}
		now := time.Now().UTC().Format(submissionTimeFormat)
		result, err := c.db.Exec("UPDATE content_submissions SET status=?,admin_note=?,reviewer_id=?,reviewed=? WHERE id=? AND status IN ('pending','revision_requested')", status, note, p.User.ID, now, id)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return errors.New("This submission is no longer awaiting review.")
		}
	default:
		return errors.New("Unknown admin action.")
	}
	http.Redirect(w, r, "/community/admin?tab=submissions&saved=1", http.StatusSeeOther)
	return nil
}

func (c *Community) uniqueArticleSlug(en, ar string) (string, error) {
	title := strings.TrimSpace(en)
	if title == "" {
		title = strings.TrimSpace(ar)
	}
	for i := 0; i < 10; i++ {
		slug := automaticSlug(title, "article")
		var count int
		if err := c.db.QueryRow("SELECT count(*) FROM library WHERE slug=?", slug).Scan(&count); err != nil {
			return "", err
		}
		if count == 0 {
			return slug, nil
		}
	}
	return "", errors.New("Unable to generate an article address.")
}

func (c *Community) approveSubmission(id, reviewerID int64, note string) error {
	sub, err := c.submissionByID(id)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("Submission not found.")
	}
	if err != nil {
		return err
	}
	if !sub.Reviewable() {
		return errors.New("This submission is no longer awaiting review.")
	}
	item := sub.Item
	item.Kind = "article"
	item.Slug = ""
	item.AuthorScholar = ""
	item.Featured = false
	item.Beginner = false
	item.Difficulty = ""
	item.Steps = nil
	if item.Image == "" {
		item.Image = "serene-courtyard.png"
	}
	if err := validateCatalogContent(c, &item); err != nil {
		return err
	}
	slug, err := c.uniqueArticleSlug(item.Title.EN, item.Title.AR)
	if err != nil {
		return err
	}
	item.Slug = slug
	b, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if len(b) > 100000 {
		return errors.New("Please keep content below 100 KB.")
	}
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(submissionTimeFormat)
	result, err := tx.Exec("UPDATE content_submissions SET status='approved',admin_note=?,reviewer_id=?,published_slug=?,reviewed=? WHERE id=? AND status IN ('pending','revision_requested')", note, reviewerID, slug, now, id)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return errors.New("This submission is no longer awaiting review.")
	}
	if _, err = tx.Exec("INSERT INTO library(slug,payload) VALUES(?,?)", slug, string(b)); err != nil {
		return errors.New("Unable to publish the article. The generated address may already be in use.")
	}
	return tx.Commit()
}
