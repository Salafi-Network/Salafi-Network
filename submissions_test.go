package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func submissionForm(title, body string) url.Values {
	return url.Values{
		"action":     {"submission-save"},
		"language":   {"en"},
		"topic":      {"study"},
		"title_en":   {title},
		"summary_en": {"A useful summary."},
		"heading_en": {"Introduction"},
		"body_en":    {body},
		"source":     {"https://example.com/source"},
		"author":     {"A Member"},
	}
}

func TestMemberContentSubmissionWorkflow(t *testing.T) {
	c, err := openCommunity(filepath.Join(t.TempDir(), "community.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.db.Close()
	if err = c.bootstrapAdmin("owner", "owner-password-12345"); err != nil {
		t.Fatal(err)
	}

	member := &forumClient{c: c, cookies: map[string]*http.Cookie{}}
	member.request("GET", "/community/register", nil)
	if w := member.request("POST", "/community/register", url.Values{"username": {"reader"}, "password": {"reader-password-12345"}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	if w := member.request("GET", "/community/contributions", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "My contributions") {
		t.Fatal(w.Body.String())
	}
	form := member.request("GET", "/community/contributions?new=1", nil)
	if form.Code != 200 {
		t.Fatal(form.Body.String())
	}
	for _, want := range []string{`data-scripture-kind="QURAN"`, `data-scripture-kind="HADITH"`, `name="title_en"`, "Submit for review"} {
		if !strings.Contains(form.Body.String(), want) {
			t.Fatalf("member editor missing %q", want)
		}
	}

	invalid := submissionForm("Invalid source article", "Body text")
	invalid.Set("source", "javascript:alert(1)")
	if w := member.request("POST", "/community/contributions", invalid); w.Code != 400 || !strings.Contains(w.Body.String(), "Invalid source article") {
		t.Fatal("unsafe source accepted or form lost", w.Code, w.Body.String())
	}

	values := submissionForm("Member submitted article", "Body with <script>alert(1)</script> and text.")
	if w := member.request("POST", "/community/contributions", values); w.Code != 303 || w.Header().Get("Location") != "/community/contributions?saved=1" {
		t.Fatal(w.Body.String())
	}
	var id int64
	var status, note, payload string
	if err := c.db.QueryRow("SELECT id,status,admin_note,payload FROM content_submissions").Scan(&id, &status, &note, &payload); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || note != "" || !strings.Contains(payload, "Member submitted article") {
		t.Fatal("submission not saved as pending", status, note)
	}
	items, err := c.catalogItems()
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Title.EN == "Member submitted article" {
			t.Fatal("unapproved submission entered the public library")
		}
	}

	owner := &forumClient{c: c, cookies: map[string]*http.Cookie{}}
	owner.request("GET", "/community/login", nil)
	if w := owner.request("POST", "/community/login", url.Values{"username": {"owner"}, "password": {"owner-password-12345"}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	queue := owner.request("GET", "/community/admin?tab=submissions", nil)
	if queue.Code != 200 {
		t.Fatal(queue.Body.String())
	}
	for _, want := range []string{"Member submitted article", "By @reader", "Pending review", "Approve and publish"} {
		if !strings.Contains(queue.Body.String(), want) {
			t.Fatalf("admin queue missing %q", want)
		}
	}

	// Regular members cannot review their own or another submission.
	if w := member.request("POST", "/community/admin", url.Values{"action": {"submission-approve"}, "id": {formatID(id)}}); w.Code == 303 {
		t.Fatal("member approved a submission")
	}
	c.db.QueryRow("SELECT status FROM content_submissions WHERE id=?", id).Scan(&status)
	if status != "pending" {
		t.Fatal("member changed submission status")
	}

	if w := owner.request("POST", "/community/admin", url.Values{"action": {"submission-revision"}, "id": {formatID(id)}, "note": {""}}); w.Code != 400 {
		t.Fatal("revision accepted without a note")
	}
	if w := owner.request("POST", "/community/admin", url.Values{"action": {"submission-revision"}, "id": {formatID(id)}, "note": {"Please add a reference."}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	c.db.QueryRow("SELECT status,admin_note FROM content_submissions WHERE id=?", id).Scan(&status, &note)
	if status != "revision_requested" || note != "Please add a reference." {
		t.Fatal("revision status/note not saved", status, note)
	}
	list := member.request("GET", "/community/contributions", nil)
	for _, want := range []string{"Revision requested", "Please add a reference.", "?edit=" + formatID(id)} {
		if !strings.Contains(list.Body.String(), want) {
			t.Fatalf("member contribution list missing %q", want)
		}
	}
	if w := member.request("GET", "/community/contributions?edit="+formatID(id), nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Member submitted article") {
		t.Fatal(w.Body.String())
	}
	edit := submissionForm("Member submitted article updated", "Updated body text.")
	edit.Set("id", formatID(id))
	if w := member.request("POST", "/community/contributions", edit); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	c.db.QueryRow("SELECT status,admin_note,payload FROM content_submissions WHERE id=?", id).Scan(&status, &note, &payload)
	if status != "pending" || note != "" || !strings.Contains(payload, "Member submitted article updated") {
		t.Fatal("resubmission did not reset to pending", status, note)
	}

	other := &forumClient{c: c, cookies: map[string]*http.Cookie{}}
	other.request("GET", "/community/register", nil)
	if w := other.request("POST", "/community/register", url.Values{"username": {"writer"}, "password": {"writer-password-12345"}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	if w := other.request("GET", "/community/contributions?edit="+formatID(id), nil); w.Code != 404 {
		t.Fatal("another member opened the submission editor")
	}
	hijack := submissionForm("Hijacked title", "Hijacked body")
	hijack.Set("id", formatID(id))
	if w := other.request("POST", "/community/contributions", hijack); w.Code != 400 {
		t.Fatal("another member edited a submission")
	}
	c.db.QueryRow("SELECT payload FROM content_submissions WHERE id=?", id).Scan(&payload)
	if strings.Contains(payload, "Hijacked") {
		t.Fatal("submission payload was overwritten")
	}

	if w := owner.request("POST", "/community/admin", url.Values{"action": {"submission-approve"}, "id": {formatID(id)}, "note": {"Looks good"}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	var slug string
	c.db.QueryRow("SELECT status,admin_note,published_slug FROM content_submissions WHERE id=?", id).Scan(&status, &note, &slug)
	if status != "approved" || note != "Looks good" || slug == "" {
		t.Fatal("approval not saved", status, note, slug)
	}
	items, _ = c.catalogItems()
	found := false
	for _, item := range items {
		if item.Title.EN == "Member submitted article updated" {
			found = item.Kind == "article" && item.Topic == "study" && item.Author == "A Member" && item.Slug == slug
		}
	}
	if !found {
		t.Fatal("approved submission missing from public library")
	}
	a, err := newApp("")
	if err != nil {
		t.Fatal(err)
	}
	a.community = c
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest("GET", "/en/articles/"+slug, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Member submitted article updated") || strings.Contains(w.Body.String(), "<script>alert(1)</script>") {
		t.Fatal("published article rendering or escaping failed", w.Code)
	}
	list = member.request("GET", "/community/contributions", nil)
	if !strings.Contains(list.Body.String(), "Approved") || !strings.Contains(list.Body.String(), "/en/articles/"+slug) || strings.Contains(list.Body.String(), "?edit="+formatID(id)) {
		t.Fatal("approved submission list state incorrect")
	}
	if w := member.request("GET", "/community/contributions?edit="+formatID(id), nil); w.Code != 404 {
		t.Fatal("approved submission still editable")
	}

	// A second submission can be rejected with feedback.
	second := submissionForm("Article to reject", "Some text.")
	if w := member.request("POST", "/community/contributions", second); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	var secondID int64
	c.db.QueryRow("SELECT id FROM content_submissions WHERE status='pending'").Scan(&secondID)
	if w := owner.request("POST", "/community/admin", url.Values{"action": {"submission-reject"}, "id": {formatID(secondID)}, "note": {"Off topic."}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	c.db.QueryRow("SELECT status FROM content_submissions WHERE id=?", secondID).Scan(&status)
	if status != "rejected" {
		t.Fatal("rejection not saved")
	}
	list = member.request("GET", "/community/contributions", nil)
	if !strings.Contains(list.Body.String(), "Rejected") || !strings.Contains(list.Body.String(), "Off topic.") {
		t.Fatal("rejected feedback missing")
	}
	if w := member.request("GET", "/community/contributions?edit="+formatID(secondID), nil); w.Code != 404 {
		t.Fatal("rejected submission editable")
	}

	// Pending submissions can be deleted by their owner, with confirmation.
	third := submissionForm("Article to withdraw", "Some text.")
	if w := member.request("POST", "/community/contributions", third); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	var thirdID int64
	c.db.QueryRow("SELECT id FROM content_submissions WHERE status='pending'").Scan(&thirdID)
	if w := member.request("POST", "/community/contributions", url.Values{"action": {"submission-delete"}, "id": {formatID(thirdID)}}); w.Code != 400 {
		t.Fatal("delete accepted without confirmation")
	}
	if w := member.request("POST", "/community/contributions", url.Values{"action": {"submission-delete"}, "id": {formatID(thirdID)}, "confirm": {"yes"}}); w.Code != 303 {
		t.Fatal(w.Body.String())
	}
	var count int
	c.db.QueryRow("SELECT count(*) FROM content_submissions WHERE id=?", thirdID).Scan(&count)
	if count != 0 {
		t.Fatal("submission not deleted")
	}
}

func formatID(id int64) string {
	return strconv.FormatInt(id, 10)
}
