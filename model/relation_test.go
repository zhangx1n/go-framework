package model_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/event"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
)

type User struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`

	Profile       *Profile  `json:"profile,omitzero" model:"has_one"`
	Articles      []Article `json:"articles,omitzero" model:"has_many"`
	ArticlesCount int       `json:"articles_count" model:"count"`
	Authored      []Article `json:"authored,omitzero" model:"has_many,foreign_key=author_email,local_key=email"`

	PopularArticles      []Article `json:"popular_articles,omitzero" model:"has_many,scope=Popular"`
	PopularArticlesCount int       `json:"popular_articles_count" model:"count"`
	HighlightedArticles  []Article `json:"highlighted_articles,omitzero" model:"has_many,scope=Highlighted"`
	LatestArticle        *Article  `json:"latest_article,omitzero" model:"has_one,of_many=latest"`
	LeastVoted           *Article  `json:"least_voted,omitzero" model:"has_one,of_many=min:votes"`
	LatestUnpopular      *Article  `json:"latest_unpopular,omitzero" model:"has_one,of_many=latest,scope=Unpopular"`
	LastEdited           *Article  `json:"last_edited,omitzero" model:"has_one,of_many=max:editor_id"`

	ArticleComments        []Comment `json:"article_comments,omitzero" model:"has_many_through,through=articles.comments"`
	ArticleCommentsCount   int       `json:"article_comments_count" model:"count"`
	PopularArticleComments []Comment `json:"popular_article_comments,omitzero" model:"has_many_through,through=popular_articles.comments"`
	LatestComment          *Comment  `json:"latest_comment,omitzero" model:"has_one_through,through=articles.comments,of_many=latest"`

	ArticlesVotes       int64    `json:"articles_votes" model:"sum=articles.votes"`
	ArticlesAvgVotes    *float64 `json:"articles_avg_votes" model:"avg=articles.votes"`
	ArticlesMinVotes    *int64   `json:"articles_min_votes" model:"min=articles.votes"`
	ArticlesMaxTitle    string   `json:"articles_max_title" model:"max=articles.title"`
	HasArticles         bool     `json:"has_articles" model:"exists=articles"`
	HasProfile          *bool    `json:"has_profile" model:"exists=profile"`
	PopularArticlesVote int64    `json:"popular_articles_vote" model:"sum=popular_articles.votes"`
}

func (User) TableName() string { return "modeltest_users" }

type Profile struct {
	ID     int64
	UserID int64
	Bio    string
}

func (Profile) TableName() string { return "modeltest_profiles" }

type Article struct {
	ID          int64  `json:"id"`
	UserID      int64  `json:"user_id"`
	EditorID    *int64 `json:"editor_id"`
	AuthorEmail string `json:"author_email"`
	Title       string `json:"title"`
	Votes       int64  `json:"votes"`

	User          *User        `json:"user,omitzero" model:"belongs_to"`
	Editor        *User        `json:"editor,omitzero" model:"belongs_to"`
	Author        *User        `json:"author,omitzero" model:"belongs_to,foreign_key=author_email,owner_key=email"`
	Comments      []Comment    `json:"comments,omitzero" model:"has_many"`
	CommentsCount *int         `json:"comments_count,omitzero" model:"count"`
	Tags          []Tag        `json:"tags,omitzero" model:"belongs_to_many"`
	Labels        []Tag        `json:"labels,omitzero" model:"belongs_to_many,table=modeltest_labels,parent_column=post_id,related_column=label_id"`
	Taggings      []ArticleTag `json:"taggings,omitzero" model:"belongs_to_many"`
	Stamped       []StampedTag `json:"stamped,omitzero" model:"belongs_to_many"`
	PinnedTags    []Tag        `json:"pinned_tags,omitzero" model:"belongs_to_many,scope=Pinned"`
	HasPinned     *bool        `json:"has_pinned,omitzero" model:"exists=pinned_tags"`
}

func (Article) TableName() string { return "modeltest_articles" }

func (Article) Popular(q *model.Builder[Article]) *model.Builder[Article] {
	return q.Where("votes", ">", 20)
}

func (Article) Unpopular(q *model.Builder[Article]) *model.Builder[Article] {
	return q.Where("votes", "<=", 20)
}

func (Article) Highlighted(q *model.Builder[Article]) *model.Builder[Article] {
	return q.Where("votes", ">", 20).OrWhere("title", "=", "Hello")
}

type Comment struct {
	ID        int64  `json:"id"`
	ArticleID int64  `json:"article_id"`
	UserID    int64  `json:"user_id"`
	Body      string `json:"body"`
	Approved  bool   `json:"approved"`

	User *User `json:"user,omitzero" model:"belongs_to"`
}

func (Comment) TableName() string { return "modeltest_comments" }

type Tag struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`

	Articles []Article `json:"articles,omitzero" model:"belongs_to_many"`
}

func (Tag) TableName() string { return "modeltest_tags" }

func (Tag) Pinned(q *model.Builder[Tag]) *model.Builder[Tag] {
	return q.Where("article_tag.pinned", "=", true)
}

// StampedTag is a tag of an article, with the timestamps of its row of
// article_tag.
type StampedTag struct {
	Tag
	Join struct {
		CreatedAt time.Time  `json:"created_at"`
		UpdatedAt *time.Time `json:"updated_at"`
	} `json:"join" model:"join"`
}

// JoinedComments wrongly holds join rows through a has_many relationship.
type JoinedComments struct {
	ID       int64
	Taggings []ArticleTag `model:"has_many"`
}

// ArticleTag is a tag of an article, with its row of article_tag.
type ArticleTag struct {
	Tag
	Join Tagging `json:"join" model:"join"`
}

type Tagging struct {
	Pinned bool    `json:"pinned"`
	Note   *string `json:"note"`
}

// blog is the rows that related creates, by name.
type blog struct {
	taylor, abigail, nuno User
	hello, second, guest  Article
	golang, rust, php     Tag
}

// related creates the tables of the relationship tests and fills them:
//
//   - Taylor wrote Hello (10 votes, edited by Abigail) and Second (50
//     votes), and has a profile. Abigail wrote Guest (5 votes). Nuno wrote
//     nothing.
//   - Hello's author email is Taylor's, Second's is Abigail's, and Guest's
//     is no user's.
//   - Hello has three comments: Abigail's and Taylor's are approved, and
//     Nuno's isn't. Guest has one approved comment, Taylor's. Second has
//     none.
//   - Hello is tagged go and rust, and Guest go. Hello is labeled php.
func related(t *testing.T, conn *db.DB) blog {
	t.Helper()
	ctx := conn.Context(t.Context())

	id, timestamp := "integer primary key autoincrement", "datetime"
	switch conn.Dialect() {
	case db.Postgres:
		id, timestamp = "bigserial primary key", "timestamp(6)"
	case db.MySQL, db.MariaDB:
		id, timestamp = "bigint unsigned auto_increment primary key", "datetime(6)"
	}
	tables := map[string]string{
		"modeltest_users":    "id " + id + ", name varchar(255) not null, email varchar(255) not null",
		"modeltest_profiles": "id " + id + ", user_id bigint not null, bio varchar(255) not null",
		"modeltest_articles": "id " + id + ", user_id bigint not null, editor_id bigint null, author_email varchar(255) not null, title varchar(255) not null, votes integer not null",
		"modeltest_comments": "id " + id + ", article_id bigint not null, user_id bigint not null, body varchar(255) not null, approved boolean not null",
		"modeltest_tags":     "id " + id + ", name varchar(255) not null",
		"article_tag":        "article_id bigint not null, tag_id bigint not null, pinned boolean not null default false, note varchar(255) null, created_at " + timestamp + " null, updated_at " + timestamp + " null, unique (article_id, tag_id)",
		"modeltest_labels":   "post_id bigint not null, label_id bigint not null",
	}
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		for _, statement := range []string{"drop table if exists " + table, "create table " + table + " (" + tables[table] + ")"} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}

	create := func(m any) {
		t.Helper()
		var err error
		switch m := m.(type) {
		case *User:
			err = model.Create(ctx, m)
		case *Profile:
			err = model.Create(ctx, m)
		case *Article:
			err = model.Create(ctx, m)
		case *Comment:
			err = model.Create(ctx, m)
		case *Tag:
			err = model.Create(ctx, m)
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	var b blog
	b.taylor = User{Name: "Taylor", Email: "taylor@laravel.com"}
	b.abigail = User{Name: "Abigail", Email: "abigail@laravel.com"}
	b.nuno = User{Name: "Nuno", Email: "nuno@laravel.com"}
	create(&b.taylor)
	create(&b.abigail)
	create(&b.nuno)
	create(&Profile{UserID: b.taylor.ID, Bio: "Creator of Laravel"})

	b.hello = Article{UserID: b.taylor.ID, EditorID: &b.abigail.ID, AuthorEmail: b.taylor.Email, Title: "Hello", Votes: 10}
	b.second = Article{UserID: b.taylor.ID, AuthorEmail: b.abigail.Email, Title: "Second", Votes: 50}
	b.guest = Article{UserID: b.abigail.ID, AuthorEmail: "nobody@laravel.com", Title: "Guest", Votes: 5}
	create(&b.hello)
	create(&b.second)
	create(&b.guest)

	create(&Comment{ArticleID: b.hello.ID, UserID: b.abigail.ID, Body: "Nice", Approved: true})
	create(&Comment{ArticleID: b.hello.ID, UserID: b.nuno.ID, Body: "Spam"})
	create(&Comment{ArticleID: b.hello.ID, UserID: b.taylor.ID, Body: "Thanks", Approved: true})
	create(&Comment{ArticleID: b.guest.ID, UserID: b.taylor.ID, Body: "Welcome", Approved: true})

	b.golang, b.rust, b.php = Tag{Name: "go"}, Tag{Name: "rust"}, Tag{Name: "php"}
	create(&b.golang)
	create(&b.rust)
	create(&b.php)
	err := db.Table("article_tag").On(conn).Insert(ctx,
		db.Values{"article_id": b.hello.ID, "tag_id": b.golang.ID},
		db.Values{"article_id": b.hello.ID, "tag_id": b.rust.ID},
		db.Values{"article_id": b.guest.ID, "tag_id": b.golang.ID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Table("modeltest_labels").On(conn).Insert(ctx, db.Values{"post_id": b.hello.ID, "label_id": b.php.ID}); err != nil {
		t.Fatal(err)
	}

	return b
}

func names[M any](models []M, name func(M) string) []string {
	out := make([]string, len(models))
	for i, m := range models {
		out[i] = name(m)
	}
	slices.Sort(out)

	return out
}

func userName(u User) string        { return u.Name }
func articleTitle(a Article) string { return a.Title }
func commentBody(c Comment) string  { return c.Body }
func tagName(tag Tag) string        { return tag.Name }

func TestWithLoadsEachKindOfRelationship(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		articles, err := model.Query[Article]().
			With("user", "editor", "author", "comments.user", "tags", "labels").
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		hello, second, guest := articles[0], articles[1], articles[2]

		if hello.User.Name != "Taylor" || second.User.Name != "Taylor" || guest.User.Name != "Abigail" {
			t.Errorf("the authors are %v, %v, and %v, want Taylor, Taylor, and Abigail", hello.User, second.User, guest.User)
		}
		if hello.Editor == nil || hello.Editor.Name != "Abigail" || second.Editor != nil {
			t.Errorf("the editors are %v and %v, want Abigail and none for a null editor_id", hello.Editor, second.Editor)
		}
		// author matches author_email with a user's email, not an ID.
		if hello.Author == nil || hello.Author.Name != "Taylor" || second.Author == nil || second.Author.Name != "Abigail" || guest.Author != nil {
			t.Errorf("the authors by email are %v, %v, and %v, want Taylor, Abigail, and none", hello.Author, second.Author, guest.Author)
		}

		if diff := cmp.Diff([]string{"Nice", "Spam", "Thanks"}, names(hello.Comments, commentBody)); diff != "" {
			t.Errorf("Hello's comments differ (-want +got):\n%s", diff)
		}
		for _, comment := range slices.Concat(hello.Comments, guest.Comments) {
			if comment.User == nil || comment.User.ID != comment.UserID {
				t.Errorf("comment %q has the user %v, want user %d", comment.Body, comment.User, comment.UserID)
			}
		}
		if second.Comments == nil || len(second.Comments) != 0 {
			t.Errorf("Second's comments are %#v, want an empty slice that isn't nil", second.Comments)
		}

		if diff := cmp.Diff([]string{"go", "rust"}, names(hello.Tags, tagName)); diff != "" {
			t.Errorf("Hello's tags differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"go"}, names(guest.Tags, tagName)); diff != "" {
			t.Errorf("Guest's tags differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"php"}, names(hello.Labels, tagName)); diff != "" {
			t.Errorf("Hello's labels, from the join table its tag names, differ (-want +got):\n%s", diff)
		}
		if second.Tags == nil || len(second.Tags) != 0 || len(second.Labels) != 0 {
			t.Errorf("Second's tags are %#v and labels %#v, want both empty", second.Tags, second.Labels)
		}

		users, err := model.Query[User]().With("profile", "articles.tags", "authored").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if users[0].Profile == nil || users[0].Profile.Bio != "Creator of Laravel" || users[1].Profile != nil {
			t.Errorf("the profiles are %v and %v, want Taylor's and none", users[0].Profile, users[1].Profile)
		}
		if diff := cmp.Diff([]string{"Hello", "Second"}, names(users[0].Articles, articleTitle)); diff != "" {
			t.Errorf("Taylor's articles differ (-want +got):\n%s", diff)
		}
		if users[2].Articles == nil || len(users[2].Articles) != 0 {
			t.Errorf("Nuno's articles are %#v, want an empty slice", users[2].Articles)
		}
		if diff := cmp.Diff([]string{"Hello"}, names(users[0].Authored, articleTitle)); diff != "" {
			t.Errorf("the articles with Taylor's email differ (-want +got):\n%s", diff)
		}
		for _, article := range users[0].Articles {
			if article.Title == "Hello" && len(article.Tags) != 2 {
				t.Errorf("Hello's nested tags are %v, want go and rust", article.Tags)
			}
		}

		// Tag's articles are the other side of Article's tags.
		tags, err := model.Query[Tag]().With("articles").Where("name", "=", "go").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Guest", "Hello"}, names(tags[0].Articles, articleTitle)); diff != "" {
			t.Errorf("the go tag's articles differ (-want +got):\n%s", diff)
		}

		// First, Find, Sole, and LazyByID load too.
		found, err := model.Query[Article]().With("tags").Find(ctx, fmt.Sprint(b.hello.ID))
		if err != nil || len(found.Tags) != 2 {
			t.Errorf("Find loaded the tags %v (%v), want go and rust", found.Tags, err)
		}
		sole, err := model.Query[Article]().With("user").Where("title", "=", "Guest").Sole(ctx)
		if err != nil || sole.User == nil || sole.User.Name != "Abigail" {
			t.Errorf("Sole loaded the user %v (%v), want Abigail", sole.User, err)
		}
		var lazy []string
		for article, err := range model.Query[Article]().With("user").LazyByID(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			lazy = append(lazy, article.Title+" by "+article.User.Name)
		}
		if diff := cmp.Diff([]string{"Hello by Taylor", "Second by Taylor", "Guest by Abigail"}, lazy); diff != "" {
			t.Errorf("LazyByID's articles differ (-want +got):\n%s", diff)
		}
	})
}

func TestUnloadedRelationshipsAreLeftOutOfJSON(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		related(t, conn)

		plain, err := model.Query[Article]().Where("title", "=", "Second").First(conn.Context(t.Context()))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(plain)
		want := `{"id":%d,"user_id":%d,"editor_id":null,"author_email":"abigail@laravel.com","title":"Second","votes":50}`
		if string(encoded) != fmt.Sprintf(want, plain.ID, plain.UserID) {
			t.Errorf("an article without relationships encoded as %s", encoded)
		}

		loaded, err := model.Query[Article]().With("comments", "tags").WithCount("comments").WithExists("pinned_tags").Where("title", "=", "Second").First(conn.Context(t.Context()))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ = json.Marshal(loaded)
		if !strings.HasSuffix(string(encoded), `"votes":50,"comments":[],"comments_count":0,"tags":[],"has_pinned":false}`) {
			t.Errorf("an article with loaded relationships encoded as %s, want empty lists, a count of 0, and has_pinned false", encoded)
		}
	})
}

func TestWithQueryConstrainsAndLimitsEachModelsRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		// Each user gets their own most-voted article, not one between them.
		users, err := model.Query[User]().
			WithQuery("articles", func(q *model.Builder[Article]) *model.Builder[Article] {
				return q.With("comments").Latest("votes").Limit(1)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, user := range users {
			got[user.Name] = names(user.Articles, articleTitle)
		}
		if diff := cmp.Diff(map[string][]string{"Taylor": {"Second"}, "Abigail": {"Guest"}, "Nuno": {}}, got); diff != "" {
			t.Errorf("the users' top articles differ (-want +got):\n%s", diff)
		}
		if articles := users[1].Articles; len(articles) != 1 || len(articles[0].Comments) != 1 || articles[0].Comments[0].Body != "Welcome" {
			t.Errorf("Abigail's articles are %+v, want Guest with its comment, which the constrained load's With loads", articles)
		}

		articles, err := model.Query[Article]().
			WithQuery("comments", func(q *model.Builder[Comment]) *model.Builder[Comment] {
				return q.Where("approved", "=", true).OrderByDesc("id").Offset(1).Limit(1)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if comments := articles[0].Comments; len(comments) != 1 || comments[0].Body != "Nice" {
			t.Errorf("Hello's second newest approved comment is %v, want Nice", comments)
		}
		if comments := articles[2].Comments; len(comments) != 0 {
			t.Errorf("Guest's comments after an offset of 1 are %v, want none", comments)
		}

		// A dotted name constrains the last relationship, and loads the
		// ones before it whole.
		users, err = model.Query[User]().
			WithQuery("articles.comments", func(q *model.Builder[Comment]) *model.Builder[Comment] {
				return q.Where("approved", "=", false)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, article := range users[0].Articles {
			if want := map[string]int{"Hello": 1, "Second": 0}[article.Title]; len(article.Comments) != want {
				t.Errorf("%s has the unapproved comments %v, want %d", article.Title, article.Comments, want)
			}
		}
	})
}

func TestWithQueryDistinctLimitDeduplicatesEachParentsRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		third := Article{UserID: b.taylor.ID, AuthorEmail: b.taylor.Email, Title: "Third", Votes: 5}
		guide := Article{UserID: b.abigail.ID, AuthorEmail: b.abigail.Email, Title: "Guide", Votes: 40}
		tips := Article{UserID: b.abigail.ID, AuthorEmail: b.abigail.Email, Title: "Tips", Votes: 20}
		for _, a := range []*Article{&third, &guide, &tips} {
			if err := model.Create(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
		// Each author's top matching articles carry two tags, so joining article_tag
		// duplicates them before Distinct runs.
		err := db.Table("article_tag").On(conn).Insert(ctx,
			db.Values{"article_id": b.second.ID, "tag_id": b.golang.ID},
			db.Values{"article_id": b.second.ID, "tag_id": b.rust.ID},
			db.Values{"article_id": third.ID, "tag_id": b.golang.ID},
			db.Values{"article_id": guide.ID, "tag_id": b.golang.ID},
			db.Values{"article_id": guide.ID, "tag_id": b.rust.ID},
			db.Values{"article_id": tips.ID, "tag_id": b.golang.ID},
			db.Values{"article_id": tips.ID, "tag_id": b.rust.ID},
		)
		if err != nil {
			t.Fatal(err)
		}

		tagIDs := []int64{b.golang.ID, b.rust.ID}
		users, err := model.Query[User]().
			WithQuery("articles", func(q *model.Builder[Article]) *model.Builder[Article] {
				return q.
					Join("article_tag", "article_tag.article_id", "=", "id").
					WhereIn("article_tag.tag_id", tagIDs).
					Distinct().
					OrderByDesc("votes").
					Limit(2)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		titlesOf := func(articles []Article) []string {
			out := make([]string, len(articles))
			for i, a := range articles {
				out[i] = a.Title
			}
			return out
		}
		got := map[string][]string{}
		for _, u := range users {
			got[u.Name] = titlesOf(u.Articles)
		}
		want := map[string][]string{
			"Taylor":  {"Second", "Hello"},
			"Abigail": {"Guide", "Tips"},
			"Nuno":    {},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("WithQuery Distinct + Limit differs (-want +got):\n%s", diff)
		}

		paged, err := model.Query[User]().
			WithQuery("articles", func(q *model.Builder[Article]) *model.Builder[Article] {
				return q.
					Join("article_tag", "article_tag.article_id", "=", "id").
					WhereIn("article_tag.tag_id", tagIDs).
					Distinct().
					OrderByDesc("votes").
					Offset(1).
					Limit(1)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		gotPaged := map[string][]string{}
		for _, u := range paged {
			gotPaged[u.Name] = titlesOf(u.Articles)
		}
		wantPaged := map[string][]string{
			"Taylor":  {"Hello"},
			"Abigail": {"Tips"},
			"Nuno":    {},
		}
		if diff := cmp.Diff(wantPaged, gotPaged); diff != "" {
			t.Errorf("WithQuery Distinct + Offset + Limit differs (-want +got):\n%s", diff)
		}

		direct, err := model.Query[Article]().
			Join("article_tag", "article_tag.article_id", "=", "id").
			WhereIn("article_tag.tag_id", tagIDs).
			Distinct().
			OrderByDesc("votes").
			Limit(2).
			LimitPer("user_id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		gotDirect := map[int64][]string{}
		for _, a := range direct {
			gotDirect[a.UserID] = append(gotDirect[a.UserID], a.Title)
		}
		wantDirect := map[int64][]string{
			b.taylor.ID:  {"Second", "Hello"},
			b.abigail.ID: {"Guide", "Tips"},
		}
		if diff := cmp.Diff(wantDirect, gotDirect); diff != "" {
			t.Errorf("model.Query Distinct + LimitPer differs (-want +got):\n%s", diff)
		}
	})
}

func TestWithCountCountsRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		articles, err := model.Query[Article]().
			WithCountQuery("comments", func(q *model.Builder[Comment]) *model.Builder[Comment] {
				return q.Where("approved", "=", true)
			}).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var counts []int
		for _, article := range articles {
			if article.CommentsCount == nil {
				t.Fatalf("%s has no comments count", article.Title)
			}
			counts = append(counts, *article.CommentsCount)
		}
		if diff := cmp.Diff([]int{2, 0, 1}, counts); diff != "" {
			t.Errorf("the approved comment counts differ (-want +got):\n%s", diff)
		}
		if articles[0].Comments != nil {
			t.Errorf("WithCount loaded the comments %v, want them left unloaded", articles[0].Comments)
		}

		users, err := model.Query[User]().WithCount("articles").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := []int{users[0].ArticlesCount, users[1].ArticlesCount, users[2].ArticlesCount}; !slices.Equal(got, []int{2, 1, 0}) {
			t.Errorf("the article counts are %v, want [2 1 0]", got)
		}
	})
}

func TestHasFiltersByRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		users := func(q *model.Builder[User]) []string {
			t.Helper()
			found, err := q.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return names(found, userName)
		}
		popular := func(q *model.Builder[Article]) *model.Builder[Article] { return q.Where("votes", ">", 20) }
		unapproved := func(q *model.Builder[Comment]) *model.Builder[Comment] { return q.Where("approved", "=", false) }

		for name, c := range map[string]struct {
			query *model.Builder[User]
			want  []string
		}{
			"has":                       {model.Query[User]().Has("articles"), []string{"Abigail", "Taylor"}},
			"doesn't have":              {model.Query[User]().DoesntHave("articles"), []string{"Nuno"}},
			"has one":                   {model.Query[User]().Has("profile"), []string{"Taylor"}},
			"where has":                 {model.Query[User]().WhereHas("articles", popular), []string{"Taylor"}},
			"nested has":                {model.Query[User]().Has("articles.comments"), []string{"Abigail", "Taylor"}},
			"nested where has":          {model.Query[User]().WhereHas("articles.comments", unapproved), []string{"Taylor"}},
			"has by email":              {model.Query[User]().Has("authored"), []string{"Abigail", "Taylor"}},
			"with other where":          {model.Query[User]().Has("articles").Where("name", "<>", "Taylor"), []string{"Abigail"}},
			"where doesn't have":        {model.Query[User]().WhereDoesntHave("articles", popular), []string{"Abigail", "Nuno"}},
			"nested where doesn't have": {model.Query[User]().WhereDoesntHave("articles.comments", unapproved), []string{"Abigail", "Nuno"}},
			"has two or more":           {model.Query[User]().HasCount("articles", ">=", 2), []string{"Taylor"}},
			"has fewer than two":        {model.Query[User]().HasCount("articles", "<", 2), []string{"Abigail", "Nuno"}},
			"has none":                  {model.Query[User]().HasCount("articles", "=", 0), []string{"Nuno"}},
			"hasn't exactly one":        {model.Query[User]().HasCount("articles", "<>", 1), []string{"Nuno", "Taylor"}},
			"where has one":             {model.Query[User]().WhereHasCount("articles", "=", 1, popular), []string{"Taylor"}},
			"where has none":            {model.Query[User]().WhereHasCount("articles", "<=", 0, popular), []string{"Abigail", "Nuno"}},
			"nested has three":          {model.Query[User]().HasCount("articles.comments", ">=", 3), []string{"Taylor"}},
		} {
			if diff := cmp.Diff(c.want, users(c.query)); diff != "" {
				t.Errorf("%s: users differ (-want +got):\n%s", name, diff)
			}
		}

		for name, c := range map[string]struct {
			query *model.Builder[Article]
			want  []string
		}{
			"belongs to":                {model.Query[Article]().Has("editor"), []string{"Hello"}},
			"doesn't have a null key":   {model.Query[Article]().DoesntHave("editor"), []string{"Guest", "Second"}},
			"belongs to many":           {model.Query[Article]().Has("tags"), []string{"Guest", "Hello"}},
			"doesn't belong to many":    {model.Query[Article]().DoesntHave("tags"), []string{"Second"}},
			"belongs to two":            {model.Query[Article]().HasCount("tags", ">=", 2), []string{"Hello"}},
			"no editor by count":        {model.Query[Article]().HasCount("editor", "=", 0), []string{"Guest", "Second"}},
			"belongs to by email":       {model.Query[Article]().Has("author"), []string{"Hello", "Second"}},
			"where has belongs to many": {model.Query[Article]().WhereHas("tags", func(q *model.Builder[Tag]) *model.Builder[Tag] { return q.Where("name", "=", "rust") }), []string{"Hello"}},
		} {
			found, err := c.query.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(c.want, names(found, articleTitle)); diff != "" {
				t.Errorf("%s: articles differ (-want +got):\n%s", name, diff)
			}
		}
	})
}

func TestFilteredRelationshipsHoldTheRowsTheirScopeKeeps(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		users, err := model.Query[User]().With("popular_articles").WithCount("popular_articles").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, user := range users {
			got[user.Name] = names(user.PopularArticles, articleTitle)
		}
		if diff := cmp.Diff(map[string][]string{"Taylor": {"Second"}, "Abigail": {}, "Nuno": {}}, got); diff != "" {
			t.Errorf("popular articles differ (-want +got):\n%s", diff)
		}
		if users[0].PopularArticlesCount != 1 || users[1].PopularArticlesCount != 0 {
			t.Errorf("popular article counts are %d and %d, want 1 and 0", users[0].PopularArticlesCount, users[1].PopularArticlesCount)
		}

		authors, err := model.Query[User]().Has("popular_articles").Get(ctx)
		if diff := cmp.Diff([]string{"Taylor"}, names(authors, userName)); err != nil || diff != "" {
			t.Errorf("users with a popular article differ (%v) (-want +got):\n%s", err, diff)
		}
		popular, err := model.Related[Article](&b.taylor, "popular_articles").Get(ctx)
		if diff := cmp.Diff([]string{"Second"}, names(popular, articleTitle)); err != nil || diff != "" {
			t.Errorf("Taylor's popular articles differ (%v) (-want +got):\n%s", err, diff)
		}

		// A belongs_to_many scope may compare the join table's columns, and
		// the relationship's writes change only the join rows it holds.
		if _, err := db.Table("article_tag").On(conn).Where("tag_id", "=", b.rust.ID).Update(ctx, db.Values{"pinned": true}); err != nil {
			t.Fatal(err)
		}
		if err := model.Load(ctx, &b.hello, "pinned_tags"); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"rust"}, names(b.hello.PinnedTags, tagName)); diff != "" {
			t.Errorf("Hello's pinned tags differ (-want +got):\n%s", diff)
		}
		if detached, err := model.Detach(ctx, &b.hello, "pinned_tags", b.golang.ID); err != nil || detached != 0 {
			t.Errorf("detaching an unpinned tag from the pinned tags deleted %d rows (%v), want 0", detached, err)
		}
		changes, err := model.Sync(ctx, &b.hello, "pinned_tags", []int64{})
		if err != nil || !slices.Equal(changes.Detached, []int64{b.rust.ID}) {
			t.Errorf("syncing no pinned tags changed %+v (%v), want rust detached", changes, err)
		}
		if err := model.Load(ctx, &b.hello, "tags"); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"go"}, names(b.hello.Tags, tagName)); diff != "" {
			t.Errorf("Hello's tags after syncing its pinned tags differ (-want +got):\n%s", diff)
		}
	})
}

// Guest has 5 votes, so it isn't a popular article, and an or in a
// constraint must not reach it past the relationship's own conditions.
func TestAnOrInAConstraintStaysInsideTheRelationship(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)
		guest := func(q *model.Builder[Article]) *model.Builder[Article] {
			return q.Where("votes", ">", 1000).OrWhere("title", "=", "Guest")
		}

		having, err := model.Query[User]().WhereHas("popular_articles", guest).Get(ctx)
		if err != nil || len(having) != 0 {
			t.Errorf("WhereHas found %v (%v), want no users", names(having, userName), err)
		}
		counted, err := model.Query[User]().WhereHasCount("popular_articles", ">=", 1, guest).Get(ctx)
		if err != nil || len(counted) != 0 {
			t.Errorf("WhereHasCount found %v (%v), want no users", names(counted, userName), err)
		}
		users, err := model.Query[User]().
			WithQuery("popular_articles", guest).
			WithCountQuery("popular_articles", guest).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range users {
			if len(user.PopularArticles) != 0 || user.PopularArticlesCount != 0 {
				t.Errorf("%s loaded popular articles %v and counted %d, want none", user.Name, names(user.PopularArticles, articleTitle), user.PopularArticlesCount)
			}
		}
	})
}

func TestAnOrInARelationshipScopeStaysInsideTheRelationship(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		abigail, err := model.Related[Article](&b.abigail, "highlighted_articles").Get(ctx)
		if err != nil || len(abigail) != 0 {
			t.Errorf("Abigail's highlighted articles are %v (%v), want none", names(abigail, articleTitle), err)
		}
		taylor, err := model.Related[Article](&b.taylor, "highlighted_articles").OrderBy("id").Get(ctx)
		if diff := cmp.Diff([]string{"Hello", "Second"}, names(taylor, articleTitle)); err != nil || diff != "" {
			t.Errorf("Taylor's highlighted articles differ (%v) (-want +got):\n%s", err, diff)
		}
		users, err := model.Query[User]().With("highlighted_articles").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, user := range users {
			got[user.Name] = names(user.HighlightedArticles, articleTitle)
		}
		if diff := cmp.Diff(map[string][]string{"Taylor": {"Hello", "Second"}, "Abigail": {}, "Nuno": {}}, got); diff != "" {
			t.Errorf("eager highlighted articles differ (-want +got):\n%s", diff)
		}
		authors, err := model.Query[User]().Has("highlighted_articles").Get(ctx)
		if diff := cmp.Diff([]string{"Taylor"}, names(authors, userName)); err != nil || diff != "" {
			t.Errorf("users with highlighted articles differ (%v) (-want +got):\n%s", err, diff)
		}

		morphConn, m := morphed(t, conn)
		mctx := morphConn.Context(t.Context())
		episodes, err := model.Query[Episode]().With("pinned_remarks").Where("id", "=", m.intro.ID).Get(mctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"First"}, names(episodes[0].PinnedRemarks, remarkBody)); diff != "" {
			t.Errorf("Intro's scoped morph_many remarks leaked another type (-want +got):\n%s", diff)
		}
		relatedRemarks, err := model.Related[Remark](&m.intro, "pinned_remarks").Get(mctx)
		if diff := cmp.Diff([]string{"First"}, names(relatedRemarks, remarkBody)); err != nil || diff != "" {
			t.Errorf("Intro's related scoped remarks differ (%v) (-want +got):\n%s", err, diff)
		}
	})
}

func TestOfManyPicksOneRelatedModel(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		title := func(a *Article) string {
			if a == nil {
				return ""
			}
			return a.Title
		}
		// An article without an editor is never the last edited.
		users, err := model.Query[User]().With("latest_article", "least_voted", "latest_unpopular", "last_edited").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][4]string{}
		for _, user := range users {
			got[user.Name] = [4]string{title(user.LatestArticle), title(user.LeastVoted), title(user.LatestUnpopular), title(user.LastEdited)}
		}
		want := map[string][4]string{"Taylor": {"Second", "Hello", "Hello", "Hello"}, "Abigail": {"Guest", "Guest", "Guest", ""}, "Nuno": {}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("the picked articles (latest, least voted, latest unpopular, last edited) differ (-want +got):\n%s", diff)
		}

		// Conditions apply to the article the relationship picked.
		helloLatest, err := model.Query[User]().WhereHas("latest_article", func(q *model.Builder[Article]) *model.Builder[Article] {
			return q.Where("title", "=", "Hello")
		}).Get(ctx)
		if err != nil || len(helloLatest) != 0 {
			t.Errorf("users whose latest article is Hello are %v (%v), want none", names(helloLatest, userName), err)
		}
		users, err = model.Query[User]().
			WithQuery("latest_article", func(q *model.Builder[Article]) *model.Builder[Article] { return q.Where("votes", "<", 20) }).
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if users[0].LatestArticle != nil || title(users[1].LatestArticle) != "Guest" {
			t.Errorf("the latest articles with fewer than 20 votes are %q and %q, want none and Guest", title(users[0].LatestArticle), title(users[1].LatestArticle))
		}

		// A tie goes to the key in the same direction, so min:votes picks
		// the smaller key.
		if err := db.Table("modeltest_articles").On(conn).Insert(ctx, db.Values{"user_id": users[1].ID, "author_email": "", "title": "Tie", "votes": 5}); err != nil {
			t.Fatal(err)
		}
		abigail, err := model.Query[User]().With("least_voted").Where("name", "=", "Abigail").First(ctx)
		if err != nil || title(abigail.LeastVoted) != "Guest" {
			t.Errorf("Abigail's least voted article is %q (%v), want Guest, which ties with Tie and has the smaller key", title(abigail.LeastVoted), err)
		}
	})
}

func TestThroughRelationshipsReachModelsThroughAnother(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		users, err := model.Query[User]().
			With("article_comments", "popular_article_comments", "latest_comment").
			WithCount("article_comments").
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, user := range users {
			latest := ""
			if user.LatestComment != nil {
				latest = user.LatestComment.Body
			}
			got[user.Name] = append(names(user.ArticleComments, commentBody), fmt.Sprint(user.ArticleCommentsCount), fmt.Sprint(len(user.PopularArticleComments)), latest)
		}
		want := map[string][]string{
			"Taylor":  {"Nice", "Spam", "Thanks", "3", "0", "Thanks"},
			"Abigail": {"Welcome", "1", "0", "Welcome"},
			"Nuno":    {"0", "0", ""},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("comments on each user's articles, their count, those on popular articles, and the latest differ (-want +got):\n%s", diff)
		}

		unapproved := func(q *model.Builder[Comment]) *model.Builder[Comment] { return q.Where("approved", "=", false) }
		spammed, err := model.Query[User]().WhereHas("article_comments", unapproved).Get(ctx)
		if diff := cmp.Diff([]string{"Taylor"}, names(spammed, userName)); err != nil || diff != "" {
			t.Errorf("users with an unapproved comment on an article differ (%v) (-want +got):\n%s", err, diff)
		}
		// The query joins the intermediate table, so it may filter by its
		// columns.
		onGuest, err := model.Related[Comment](&b.abigail, "article_comments").Where("modeltest_articles.title", "=", "Guest").Get(ctx)
		if diff := cmp.Diff([]string{"Welcome"}, names(onGuest, commentBody)); err != nil || diff != "" {
			t.Errorf("comments on Abigail's Guest differ (%v) (-want +got):\n%s", err, diff)
		}
	})
}

func TestRelationshipAggregatesFillTheirFields(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		users, err := model.Query[User]().
			WithSum("articles", "votes").
			WithAvg("articles", "votes").
			WithMin("articles", "votes").
			WithMax("articles", "title").
			WithSum("popular_articles", "votes").
			WithExists("articles", "profile").
			OrderBy("id").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		type aggregates struct {
			Sum, Popular int64
			Avg          *float64
			Min          *int64
			MaxTitle     string
			Has          bool
			Profile      *bool
		}
		got := map[string]aggregates{}
		for _, u := range users {
			got[u.Name] = aggregates{u.ArticlesVotes, u.PopularArticlesVote, u.ArticlesAvgVotes, u.ArticlesMinVotes, u.ArticlesMaxTitle, u.HasArticles, u.HasProfile}
		}
		yes, no := true, false
		avg, five, ten := 30.0, int64(5), int64(10)
		fiveF := 5.0
		want := map[string]aggregates{
			"Taylor":  {60, 50, &avg, &ten, "Second", true, &yes},
			"Abigail": {5, 0, &fiveF, &five, "Guest", true, &no},
			"Nuno":    {0, 0, nil, nil, "", false, &no},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("aggregates differ (-want +got):\n%s", diff)
		}

		// A join-row column aggregates too, and a model you have loads them.
		if _, err := db.Table("article_tag").On(conn).Where("tag_id", "=", b.rust.ID).Update(ctx, db.Values{"pinned": true}); err != nil {
			t.Fatal(err)
		}
		articles, err := model.Query[Article]().WithExists("pinned_tags").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if articles[0].HasPinned == nil || !*articles[0].HasPinned || articles[2].HasPinned == nil || *articles[2].HasPinned {
			t.Errorf("Hello and Guest have pinned tags %v and %v, want true and false", articles[0].HasPinned, articles[2].HasPinned)
		}
	})
}

func TestLoadLoadsIntoModelsYouHave(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		hello := b.hello
		if err := model.Load(ctx, &hello, "comments.user", "tags"); err != nil {
			t.Fatal(err)
		}
		if len(hello.Comments) != 3 || hello.Comments[0].User == nil || len(hello.Tags) != 2 {
			t.Errorf("Load loaded the comments %v and tags %v", hello.Comments, hello.Tags)
		}

		// Load replaces what a field holds.
		hello.Tags = []Tag{{Name: "stale"}}
		if err := model.Load(ctx, &hello, "tags"); err != nil || len(hello.Tags) != 2 {
			t.Errorf("Load again loaded %v (%v), want the two tags in place of the stale one", hello.Tags, err)
		}

		users := []User{b.taylor, b.abigail, b.nuno}
		if err := model.LoadMany(ctx, users, "profile", "articles"); err != nil {
			t.Fatal(err)
		}
		if users[0].Profile == nil || users[1].Profile != nil || len(users[0].Articles) != 2 || len(users[1].Articles) != 1 || users[2].Articles == nil {
			t.Errorf("LoadMany loaded %+v", users)
		}
		if err := model.LoadMany(ctx, []User{}, "articles"); err != nil {
			t.Errorf("LoadMany of no users returned %v", err)
		}

		// LoadQuery and LoadManyQuery apply the clauses, and the Limit, to
		// each model's articles.
		topArticle := func(q *model.Builder[Article]) *model.Builder[Article] { return q.OrderByDesc("votes").Limit(1) }
		taylorsTop := b.taylor
		if err := model.LoadQuery(ctx, &taylorsTop, "articles", topArticle); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Second"}, titlesOf(taylorsTop.Articles, articleTitle)); diff != "" {
			t.Errorf("LoadQuery loaded Taylor's articles (-want +got):\n%s", diff)
		}
		tops := []User{b.taylor, b.abigail, b.nuno}
		if err := model.LoadManyQuery(ctx, tops, "articles", topArticle); err != nil {
			t.Fatal(err)
		}
		var got [][]string
		for _, u := range tops {
			got = append(got, titlesOf(u.Articles, articleTitle))
		}
		if diff := cmp.Diff([][]string{{"Second"}, {"Guest"}, {}}, got); diff != "" {
			t.Errorf("LoadManyQuery loaded each user's top article (-want +got):\n%s", diff)
		}

		taylor := b.taylor
		for _, err := range []error{
			model.LoadCount(ctx, &taylor, "articles", "popular_articles"),
			model.LoadExists(ctx, &taylor, "articles", "profile"),
			model.LoadSum(ctx, &taylor, "articles", "votes"),
			model.LoadAvg(ctx, &taylor, "articles", "votes"),
			model.LoadMin(ctx, &taylor, "articles", "votes"),
			model.LoadMax(ctx, &taylor, "articles", "title"),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		if taylor.ArticlesCount != 2 || taylor.PopularArticlesCount != 1 || !taylor.HasArticles || taylor.HasProfile == nil || !*taylor.HasProfile ||
			taylor.ArticlesVotes != 60 || taylor.ArticlesAvgVotes == nil || *taylor.ArticlesAvgVotes != 30 ||
			taylor.ArticlesMinVotes == nil || *taylor.ArticlesMinVotes != 10 || taylor.ArticlesMaxTitle != "Second" {
			t.Errorf("the Load aggregates gave Taylor %+v", taylor)
		}
		nuno := b.nuno
		if err := model.LoadSum(ctx, &nuno, "articles", "votes"); err != nil || nuno.ArticlesVotes != 0 {
			t.Errorf("LoadSum gave Nuno %d (%v), want 0 without articles", nuno.ArticlesVotes, err)
		}
	})
}

func TestSelectMakesAModelQueryASubquery(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		popular := model.Query[Article]().Where("votes", ">", 20).Select("user_id")
		users, err := model.Query[User]().WhereIn("id", popular).Get(ctx)
		if err != nil || len(users) != 1 || users[0].Name != "Taylor" {
			t.Errorf("the users with popular articles are %+v (%v), want Taylor", users, err)
		}

		names, err := db.Table("modeltest_users").On(conn).WhereNotIn("id", model.Query[Article]().Select("user_id")).Pluck[string](ctx, "name")
		if err != nil || !slices.Equal(names, []string{"Nuno"}) {
			t.Errorf("the users without articles are %v (%v), want Nuno", names, err)
		}
	})
}

func TestChunkReadsPagesInTheQuerysOrder(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		var pages [][]string
		var loaded []int
		for articles, err := range model.Query[Article]().With("comments").OrderByDesc("user_id").Chunk(ctx, 2) {
			if err != nil {
				t.Fatal(err)
			}
			page := make([]string, len(articles))
			for i, article := range articles {
				page[i] = article.Title
				loaded = append(loaded, len(article.Comments))
			}
			pages = append(pages, page)
		}
		if diff := cmp.Diff([][]string{{"Guest", "Hello"}, {"Second"}}, pages); diff != "" {
			t.Errorf("pages differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]int{1, 3, 0}, loaded); diff != "" {
			t.Errorf("each page's loaded comments differ (-want +got):\n%s", diff)
		}

		pages = nil
		for articles, err := range model.Query[Article]().Chunk(ctx, 3) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, names(articles, articleTitle))
		}
		if len(pages) != 1 || len(pages[0]) != 3 {
			t.Errorf("a query of three articles in pages of three read %v, want one page", pages)
		}

		pages = nil
		for articles, err := range model.Query[Article]().Latest("id").Offset(1).Limit(2).Chunk(ctx, 1) {
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, names(articles, articleTitle))
		}
		if diff := cmp.Diff([][]string{{"Second"}, {"Hello"}}, pages); diff != "" {
			t.Errorf("the pages of a query's limit and offset differ (-want +got):\n%s", diff)
		}
	})
}

func TestReplicateLeavesOutRelationshipsAndCounts(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		hello, err := model.Query[Article]().With("user", "comments").WithCount("comments").Where("title", "=", "Hello").First(ctx)
		if err != nil {
			t.Fatal(err)
		}
		copied := model.Replicate(hello)
		if copied.User != nil || copied.Comments != nil || copied.CommentsCount != nil || copied.UserID != hello.UserID {
			t.Errorf("the copy is %+v, want Hello's columns without its relationships and counts", copied)
		}
		if hello.User == nil || len(hello.Comments) != 3 {
			t.Errorf("the original lost its relationships: %+v", hello)
		}
	})
}

func TestRelatedQueriesOneModelsRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)

		approved, err := model.Related[Comment](&b.hello, "comments").Where("approved", "=", true).Count(ctx)
		if err != nil || approved != 2 {
			t.Errorf("Hello has %d approved comments (%v), want 2", approved, err)
		}
		bodies, err := model.Related[Comment](&b.hello, "comments").With("user").Latest("id").Get(ctx)
		if err != nil || len(bodies) != 3 || bodies[0].Body != "Thanks" || bodies[0].User.Name != "Taylor" {
			t.Errorf("Hello's newest comment is %+v (%v), want Taylor's Thanks", bodies, err)
		}

		tags, err := model.Related[Tag](&b.hello, "tags").OrderByDesc("name").Pluck[string](ctx, "name")
		if diff := cmp.Diff([]string{"rust", "go"}, tags); err != nil || diff != "" {
			t.Errorf("Hello's tags differ (%v) (-want +got):\n%s", err, diff)
		}
		author, err := model.Related[User](&b.guest, "user").First(ctx)
		if err != nil || author.Name != "Abigail" {
			t.Errorf("Guest's user is %q (%v), want Abigail", author.Name, err)
		}
		if _, err := model.Related[User](&b.second, "editor").First(ctx); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("Second's editor returned %v, want a NotFoundError for its null editor_id", err)
		}
		if _, err := model.Related[Profile](&b.abigail, "profile").First(ctx); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("Abigail's profile returned %v, want a NotFoundError", err)
		}
	})
}

type NullableAuthor struct {
	ID     int64
	Handle *string
	Notes  []NullableNote `model:"has_many,foreign_key=author_handle,local_key=handle"`
}

func (NullableAuthor) TableName() string { return "modeltest_nullable_authors" }

type NullableNote struct {
	ID           int64
	AuthorHandle *string
	Body         string
	Author       *NullableAuthor `model:"belongs_to,foreign_key=author_handle,owner_key=handle"`
}

func (NullableNote) TableName() string { return "modeltest_nullable_notes" }

func TestRelatedAndWhereBelongsToNeverMatchNullKeys(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		schema := conn.Schema()
		for _, table := range []string{"modeltest_nullable_notes", "modeltest_nullable_authors"} {
			if err := schema.DropIfExists(ctx, table); err != nil {
				t.Fatal(err)
			}
		}
		if err := schema.Create(ctx, "modeltest_nullable_authors", func(table *db.Blueprint) {
			table.ID()
			table.String("handle").Nullable()
		}); err != nil {
			t.Fatal(err)
		}
		if err := schema.Create(ctx, "modeltest_nullable_notes", func(table *db.Blueprint) {
			table.ID()
			table.String("author_handle").Nullable()
			table.String("body")
		}); err != nil {
			t.Fatal(err)
		}

		handle := "taylor"
		anonymous := NullableAuthor{}
		taylor := NullableAuthor{Handle: &handle}
		orphan := NullableNote{Body: "Orphan"}
		signed := NullableNote{AuthorHandle: &handle, Body: "Signed"}
		for _, err := range []error{
			model.Create(ctx, &anonymous),
			model.Create(ctx, &taylor),
			model.Create(ctx, &orphan),
			model.Create(ctx, &signed),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}

		notes, err := model.Related[NullableNote](&anonymous, "notes").Get(ctx)
		if err != nil || len(notes) != 0 {
			t.Errorf("Related on a null local_key returned %+v (%v), want none", notes, err)
		}
		deleted, err := model.Related[NullableNote](&anonymous, "notes").Delete(ctx)
		if err != nil || deleted != 0 {
			t.Errorf("Related.Delete on a null local_key deleted %d rows (%v), want 0", deleted, err)
		}
		if _, err := model.Related[NullableAuthor](&orphan, "author").First(ctx); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("Related on a null foreign_key returned %v, want NotFoundError", err)
		}
		byNull, err := model.Query[NullableNote]().WhereBelongsTo("author", &anonymous).Get(ctx)
		if err != nil || len(byNull) != 0 {
			t.Errorf("WhereBelongsTo with a null owner_key returned %+v (%v), want none", byNull, err)
		}

		taylorNotes, err := model.Related[NullableNote](&taylor, "notes").Get(ctx)
		if err != nil || len(taylorNotes) != 1 || taylorNotes[0].Body != "Signed" {
			t.Errorf("Related on a non-null local_key returned %+v (%v), want Signed", taylorNotes, err)
		}
		foundAuthor, err := model.Related[NullableAuthor](&signed, "author").First(ctx)
		if err != nil || foundAuthor.ID != taylor.ID {
			t.Errorf("Related on a non-null foreign_key returned %+v (%v), want Taylor", foundAuthor, err)
		}
		byTaylor, err := model.Query[NullableNote]().WhereBelongsTo("author", &taylor).Get(ctx)
		if err != nil || len(byTaylor) != 1 || byTaylor[0].Body != "Signed" {
			t.Errorf("WhereBelongsTo with a non-null owner_key returned %+v (%v), want Signed", byTaylor, err)
		}
	})
}

func TestAttachDetachAndSyncWriteJoinRows(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)
		tags := func(article *Article, relation string) []string {
			t.Helper()
			names, err := model.Related[Tag](article, relation).OrderBy("name").Pluck[string](ctx, "name")
			if err != nil {
				t.Fatal(err)
			}
			return names
		}

		if err := model.Attach(ctx, &b.second, "tags", b.golang.ID, b.php.ID); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"go", "php"}, tags(&b.second, "tags")); diff != "" {
			t.Errorf("after Attach, Second's tags differ (-want +got):\n%s", diff)
		}

		detached, err := model.Detach(ctx, &b.second, "tags", b.php.ID, b.rust.ID)
		if err != nil || detached != 1 {
			t.Errorf("Detach deleted %d join rows (%v), want 1, since rust wasn't attached", detached, err)
		}
		if diff := cmp.Diff([]string{"go"}, tags(&b.second, "tags")); diff != "" {
			t.Errorf("after Detach, Second's tags differ (-want +got):\n%s", diff)
		}

		changes, err := model.Sync(ctx, &b.hello, "tags", []int64{b.rust.ID, b.php.ID, b.php.ID})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(model.Changes[int64]{Attached: []int64{b.php.ID}, Detached: []int64{b.golang.ID}, Updated: []int64{}}, changes); diff != "" {
			t.Errorf("Sync's changes differ (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"php", "rust"}, tags(&b.hello, "tags")); diff != "" {
			t.Errorf("after Sync, Hello's tags differ (-want +got):\n%s", diff)
		}
		// Sync didn't touch another article's join rows.
		if diff := cmp.Diff([]string{"go"}, tags(&b.guest, "tags")); diff != "" {
			t.Errorf("after Sync, Guest's tags differ (-want +got):\n%s", diff)
		}

		changes, err = model.Sync(ctx, &b.hello, "labels", []int64{})
		if err != nil || len(changes.Attached) != 0 || !slices.Equal(changes.Detached, []int64{b.php.ID}) || len(tags(&b.hello, "labels")) != 0 {
			t.Errorf("syncing no labels returned %+v (%v), want php detached", changes, err)
		}
		if err := model.Attach(ctx, &b.hello, "labels", b.golang.ID); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"go"}, tags(&b.hello, "labels")); diff != "" {
			t.Errorf("after Attach, Hello's labels differ (-want +got):\n%s", diff)
		}

		// Toggle detaches the linked keys it's given, and attaches the others.
		changes, err = model.Toggle(ctx, &b.guest, "tags", []int64{b.golang.ID, b.rust.ID, b.rust.ID})
		if diff := cmp.Diff(model.Changes[int64]{Attached: []int64{b.rust.ID}, Detached: []int64{b.golang.ID}, Updated: []int64{}}, changes); err != nil || diff != "" {
			t.Errorf("Toggle's changes differ (%v) (-want +got):\n%s", err, diff)
		}
		if diff := cmp.Diff([]string{"rust"}, tags(&b.guest, "tags")); diff != "" {
			t.Errorf("after Toggle, Guest's tags differ (-want +got):\n%s", diff)
		}

		unsaved := Article{Title: "Unsaved"}
		if err := model.Attach(ctx, &unsaved, "tags", b.golang.ID); err == nil || !strings.Contains(err.Error(), "model.Create") {
			t.Errorf("Attach to an article without an ID returned %v, want an error that says to create it", err)
		}
	})
}

func TestJoinRowWritesSetTheirColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)
		type joinRow struct {
			TagID  int64
			Pinned bool
			Note   *string
		}
		rows := func(article *Article) []joinRow {
			t.Helper()
			rows, err := db.Table("article_tag").On(conn).Select("tag_id", "pinned", "note").Where("article_id", "=", article.ID).OrderBy("tag_id").Get[joinRow](ctx)
			if err != nil {
				t.Fatal(err)
			}
			return rows
		}
		note := func(text string) *string { return &text }

		// The rows have different columns, so they can't share a statement.
		err := model.AttachWith(ctx, &b.second, "tags", map[int64]db.Values{
			b.golang.ID: {"pinned": true},
			b.php.ID:    {"note": "Legacy"},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []joinRow{{b.golang.ID, true, nil}, {b.php.ID, false, note("Legacy")}}
		if diff := cmp.Diff(want, rows(&b.second)); diff != "" {
			t.Errorf("after AttachWith, Second's join rows differ (-want +got):\n%s", diff)
		}

		if err := model.UpdateJoinRow(ctx, &b.second, "tags", b.php.ID, db.Values{"pinned": true}); err != nil {
			t.Fatal(err)
		}
		want[1].Pinned = true
		if diff := cmp.Diff(want, rows(&b.second)); diff != "" {
			t.Errorf("after UpdateJoinRow, Second's join rows differ (-want +got):\n%s", diff)
		}

		// SyncWith detaches go, keeps php with new values, and attaches rust
		// with its own.
		changes, err := model.SyncWith(ctx, &b.second, "tags", map[int64]db.Values{
			b.php.ID:  {"pinned": false, "note": "Kept"},
			b.rust.ID: {"pinned": true},
		})
		if diff := cmp.Diff(model.Changes[int64]{Attached: []int64{b.rust.ID}, Detached: []int64{b.golang.ID}, Updated: []int64{b.php.ID}}, changes); err != nil || diff != "" {
			t.Errorf("SyncWith's changes differ (%v) (-want +got):\n%s", err, diff)
		}
		want = []joinRow{{b.rust.ID, true, nil}, {b.php.ID, false, note("Kept")}}
		slices.SortFunc(want, func(a, b joinRow) int { return int(a.TagID - b.TagID) })
		if diff := cmp.Diff(want, rows(&b.second)); diff != "" {
			t.Errorf("after SyncWith, Second's join rows differ (-want +got):\n%s", diff)
		}
		// Another article's join rows keep their values.
		if diff := cmp.Diff([]joinRow{{b.golang.ID, false, nil}}, rows(&b.guest)); diff != "" {
			t.Errorf("after SyncWith, Guest's join rows differ (-want +got):\n%s", diff)
		}
	})
}

func TestEagerLoadingRunsOneQueryPerRelationship(t *testing.T) {
	var queries atomic.Int64
	logger := slog.New(countingHandler{&queries})
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", Logger: logger}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	related(t, conn)

	queries.Store(0)
	articles, err := model.Query[Article]().With("user", "comments.user", "tags").WithCount("comments").Get(conn.Context(t.Context()))
	if err != nil || len(articles) != 3 {
		t.Fatalf("read %d articles (%v)", len(articles), err)
	}
	// The articles, their users, their comments, the comments' users, their
	// tags, and their comment counts.
	if n := queries.Load(); n != 6 {
		t.Errorf("eager loading ran %d queries for 3 articles, want 6", n)
	}
}

func TestLoadMissingLoadsOnlyWhatModelsDontHold(t *testing.T) {
	var queries atomic.Int64
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", Logger: slog.New(countingHandler{&queries})}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	b := related(t, conn)
	ctx := conn.Context(t.Context())

	articles := []Article{b.hello, b.second, b.guest}
	articles[0].User = &User{Name: "Held"}
	queries.Store(0)
	if err := model.LoadManyMissing(ctx, articles, "user"); err != nil {
		t.Fatal(err)
	}
	if got := []string{articles[0].User.Name, articles[1].User.Name, articles[2].User.Name}; !slices.Equal(got, []string{"Held", "Taylor", "Abigail"}) || queries.Load() != 1 {
		t.Errorf("LoadManyMissing loaded the users %v in %d queries, want Held kept and the others loaded in 1", got, queries.Load())
	}

	queries.Store(0)
	if err := model.LoadManyMissing(ctx, articles, "user"); err != nil || queries.Load() != 0 {
		t.Errorf("LoadManyMissing ran %d queries (%v) when every article held its user, want none", queries.Load(), err)
	}

	// A nested load loads the comments of every article, including the
	// articles that Taylor already held.
	users := []User{b.taylor, b.abigail}
	users[0].Articles = []Article{b.hello}
	queries.Store(0)
	if err := model.LoadManyMissing(ctx, users, "articles.comments"); err != nil {
		t.Fatal(err)
	}
	if len(users[0].Articles) != 1 || len(users[0].Articles[0].Comments) != 3 || len(users[1].Articles) != 1 || len(users[1].Articles[0].Comments) != 1 || queries.Load() != 2 {
		t.Errorf("LoadManyMissing loaded %+v in %d queries, want Taylor's held article and Abigail's loaded one with their comments in 2", users, queries.Load())
	}

	hello := b.hello
	hello.Tags = []Tag{{Name: "held"}}
	if err := model.LoadMissing(ctx, &hello, "tags", "user"); err != nil || len(hello.Tags) != 1 || hello.User == nil || hello.User.Name != "Taylor" {
		t.Errorf("LoadMissing loaded the tags %v and the user %v (%v), want the held tag kept and Taylor loaded", hello.Tags, hello.User, err)
	}
}

type countingHandler struct{ queries *atomic.Int64 }

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h countingHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "query" {
		h.queries.Add(1)
	}
	return nil
}

func (h countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h countingHandler) WithGroup(string) slog.Handler { return h }

// Broken has a relationship field of the wrong type.
type Broken struct {
	ID    int64
	Owner User `model:"belongs_to"`
}

type ScopeMissing struct {
	ID    int64
	Posts []Post `model:"has_many,scope=Featured"`
}

type OfManyBroken struct {
	ID     int64
	Latest *Article `model:"has_one,of_many=newest"`
}

type ThroughBroken struct {
	ID       int64
	Articles []Article `model:"has_many"`
	Authors  []User    `model:"has_many_through,through=articles.user"`
}

type AvgBroken struct {
	ID       int64
	Articles []Article `model:"has_many"`
	Average  string    `model:"avg=articles.votes"`
}

func TestRelationshipMistakesPanicWithTheFix(t *testing.T) {
	conn := db.Unavailable(nil)
	article := Article{ID: 1}

	for name, c := range map[string]struct {
		use  func()
		want string
	}{
		"unknown": {
			func() { model.Query[Article]().With("coments") },
			`model: Article has no relationship "coments": its relationships are user, editor, author, comments, tags, labels, taggings, stamped, pinned_tags`,
		},
		"unknown nested": {
			func() { model.Query[Article]().With("comments.author") },
			`model: Comment has no relationship "author": its relationships are user`,
		},
		"none": {
			func() { model.Query[Post]().Has("comments") },
			`model: Post has no relationship "comments": it has none, so tag a field such as model:"has_many"`,
		},
		"no count field": {
			func() { model.Query[Article]().WithCount("tags") },
			"model: Article's tags has no count field: add TagsCount *int `json:\"tags_count,omitzero\" model:\"count\"`",
		},
		"wrong builder": {
			func() {
				model.Query[Article]().WithQuery("comments", func(q *model.Builder[Tag]) *model.Builder[Tag] { return q })
			},
			"model: Article's comments are model_test.Comment models, but WithQuery was given a function of a *model.Builder[model_test.Tag]",
		},
		"attach to has many": {
			func() { _ = model.Attach(conn.Context(t.Context()), &article, "comments", 1) },
			"model: Attach writes a join table, but Article's comments is a has_many relationship, not belongs_to_many, morph_to_many, or morphed_by_many",
		},
		"join row in a model query": {
			func() { model.Query[ArticleTag]() },
			"model: model_test.ArticleTag holds a Tag with its join row, so it's read through the relationship that joins them, with model.Related[model_test.ArticleTag] or With",
		},
		"join row in a write": {
			func() { _ = model.Create(conn.Context(t.Context()), &ArticleTag{}) },
			"model: Create takes a model, but model_test.ArticleTag holds a Tag with its join row: pass the Tag it embeds, such as &x.Tag",
		},
		"join row through has many": {
			func() { model.Query[JoinedComments]() },
			"model: JoinedComments.Taggings is a has_many relationship, but model_test.ArticleTag holds a join row, which only a belongs_to_many relationship has",
		},
		"join row through a relationship without one": {
			func() { model.Related[ArticleTag](&User{ID: 1}, "articles") },
			"model: User's articles are model_test.Article models, but Related was given a function of a *model.Builder[model_test.ArticleTag]",
		},
		"create through belongs to": {
			func() { _ = model.CreateRelated(conn.Context(t.Context()), &article, "user", &User{}) },
			"model: CreateRelated creates a model whose row refers to the Article, but Article's user is the Article's foreign key: create the User with model.Create, then set the key",
		},
		"create the wrong model": {
			func() { _ = model.CreateRelated(conn.Context(t.Context()), &article, "comments", &Tag{}) },
			"model: Article's comments are model_test.Comment models, but CreateRelated was given a model_test.Tag",
		},
		"create through a through relationship": {
			func() {
				_ = model.CreateRelated(conn.Context(t.Context()), &User{ID: 1}, "article_comments", &Comment{})
			},
			"model: CreateRelated writes through User's article_comments, but a through relationship only reads: write through Article's comments relationship instead",
		},
		"missing scope": {
			func() { model.Query[ScopeMissing]().Has("posts") },
			"model: ScopeMissing.Posts's tag has the option scope=Featured, so Post has the method func (Post) Featured(q *model.Builder[Post]) *model.Builder[Post]",
		},
		"of_many": {
			func() { model.Query[OfManyBroken]() },
			"model: OfManyBroken.Latest's tag has the option of_many=newest, but of_many is latest, oldest, max:column, or min:column",
		},
		"through a belongs_to": {
			func() { model.Query[ThroughBroken]().Has("authors") },
			"model: ThroughBroken.Authors reaches its models through Article's user, which is a belongs_to relationship, but a through relationship reaches them through has_one, has_many, morph_one, or morph_many relationships without of_many",
		},
		"no aggregate field": {
			func() { model.Query[Article]().WithSum("comments", "id") },
			`model: Article has no field for the sum of its comments: add a field tagged model:"sum=comments.id"`,
		},
		"aggregate field type": {
			func() { model.Query[AvgBroken]() },
			`model: AvgBroken.Average is tagged model:"avg=articles.votes", so it's a float or a pointer to one, but it's a string`,
		},
		"count operator": {
			func() { model.Query[User]().HasCount("articles", "like", 2) },
			`model: a count compares with =, <>, <, <=, >, or >=, not "like"`,
		},
		"wrong field type": {
			func() { model.Query[Broken]() },
			"model: Broken.Owner is a belongs_to relationship, so it's a pointer to a model, but it's a model_test.User",
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); got != c.want {
					t.Errorf("panicked with %q, want %q", got, c.want)
				}
			}()
			c.use()
		})
	}
}

func TestJoinRowsLoadWithTheirRelatedModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)
		if err := model.UpdateJoinRow(ctx, &b.hello, "tags", b.rust.ID, db.Values{"pinned": true, "note": "Fast"}); err != nil {
			t.Fatal(err)
		}
		fast := "Fast"
		golang := tagging(b.golang, Tagging{})
		rust := tagging(b.rust, Tagging{Pinned: true, Note: &fast})
		byName := func(taggings []ArticleTag) []ArticleTag {
			return slices.SortedFunc(slices.Values(taggings), func(a, b ArticleTag) int { return strings.Compare(a.Name, b.Name) })
		}

		articles, err := model.Query[Article]().With("taggings.articles").OrderBy("id").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		hello, second := articles[0], articles[1]
		if diff := cmp.Diff([]ArticleTag{golang, rust}, byName(hello.Taggings), ignoreArticles); diff != "" {
			t.Errorf("Hello's taggings differ (-want +got):\n%s", diff)
		}
		if second.Taggings == nil || len(second.Taggings) != 0 {
			t.Errorf("Second's taggings are %#v, want an empty slice that isn't nil", second.Taggings)
		}
		// The tags' own relationships load into each element.
		if diff := cmp.Diff([]string{"Guest", "Hello"}, names(byName(hello.Taggings)[0].Articles, articleTitle)); diff != "" {
			t.Errorf("the go tagging's articles differ (-want +got):\n%s", diff)
		}

		pinned, err := model.Query[Article]().
			WithQuery("taggings", func(q *model.Builder[ArticleTag]) *model.Builder[ArticleTag] {
				return q.Where("article_tag.pinned", "=", true)
			}).
			Find(ctx, b.hello.ID)
		if diff := cmp.Diff([]ArticleTag{rust}, pinned.Taggings, ignoreArticles); err != nil || diff != "" {
			t.Errorf("WithQuery on a join-row column returned (%v) (-want +got):\n%s", err, diff)
		}

		// Related reads join rows through any belongs_to_many relationship,
		// including one whose field holds plain tags.
		for _, relation := range []string{"taggings", "tags"} {
			got, err := model.Related[ArticleTag](&b.hello, relation).OrderByDesc("article_tag.pinned").Get(ctx)
			if diff := cmp.Diff([]ArticleTag{rust, golang}, got, ignoreArticles); err != nil || diff != "" {
				t.Errorf("Related[ArticleTag] through %s returned (%v) (-want +got):\n%s", relation, err, diff)
			}
		}
		found, err := model.Related[ArticleTag](&b.hello, "tags").Find(ctx, b.rust.ID)
		if diff := cmp.Diff(rust, found, ignoreArticles); err != nil || diff != "" {
			t.Errorf("Find of a tagging returned (%v) (-want +got):\n%s", err, diff)
		}
		if _, err := model.Related[ArticleTag](&b.second, "tags").First(ctx); !errors.As(err, new(*db.NotFoundError)) {
			t.Errorf("First of an article without tags returned %v, want a *db.NotFoundError", err)
		}
		var chunks [][]ArticleTag
		for chunk, err := range model.Related[ArticleTag](&b.hello, "tags").ChunkByID(ctx, 1) {
			if err != nil {
				t.Fatal(err)
			}
			chunks = append(chunks, chunk)
		}
		if diff := cmp.Diff([][]ArticleTag{{golang}, {rust}}, chunks, ignoreArticles); diff != "" {
			t.Errorf("ChunkByID's pages differ (-want +got):\n%s", diff)
		}

		page, err := model.Related[ArticleTag](&b.hello, "tags").OrderBy("name").Paginate(ctx, pagination.Page{Number: 2, Size: 1})
		if err != nil || page.Total() != 2 || len(page.Items()) != 1 || cmp.Diff(rust, page.Items()[0], ignoreArticles) != "" {
			t.Errorf("Paginate's second page returned %+v (%v), want rust with its join row of 2 taggings", page, err)
		}

		// A plain query of the related models filters and orders by the
		// join table's columns too.
		order, err := model.Related[Tag](&b.hello, "tags").OrderByDesc("article_tag.pinned").Pluck[string](ctx, "name")
		if diff := cmp.Diff([]string{"rust", "go"}, order); err != nil || diff != "" {
			t.Errorf("ordering by a join-row column returned (%v) (-want +got):\n%s", err, diff)
		}
		withPinned, err := model.Query[Article]().
			WhereHas("tags", func(q *model.Builder[Tag]) *model.Builder[Tag] { return q.Where("article_tag.pinned", "=", true) }).
			Pluck[string](ctx, "title")
		if diff := cmp.Diff([]string{"Hello"}, withPinned); err != nil || diff != "" {
			t.Errorf("WhereHas on a join-row column returned (%v) (-want +got):\n%s", err, diff)
		}
		encoded, err := json.Marshal(rust)
		if want := fmt.Sprintf(`{"id":%d,"name":"rust","join":{"pinned":true,"note":"Fast"}}`, b.rust.ID); err != nil || string(encoded) != want {
			t.Errorf("a tagging encodes as %s (%v), want %s", encoded, err, want)
		}
	})
}

var ignoreArticles = cmp.FilterPath(func(p cmp.Path) bool { return p.Last().String() == ".Articles" }, cmp.Ignore())

func tagging(tag Tag, join Tagging) ArticleTag {
	tag.Articles = nil
	return ArticleTag{Tag: tag, Join: join}
}

func TestCreateRelatedSetsTheKeysThatLinkTheModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)
		var heard []string
		ctx = withEvents(ctx, []event.Listener{
			event.Listen(func(_ context.Context, e model.Created[Comment]) error {
				heard = append(heard, "comment "+e.Model.Body)
				return nil
			}),
			event.Listen(func(_ context.Context, e model.Created[Tag]) error {
				heard = append(heard, "tag "+e.Model.Name)
				return nil
			}),
		})

		comment := Comment{UserID: b.nuno.ID, Body: "First!"}
		if err := model.CreateRelated(ctx, &b.second, "comments", &comment); err != nil {
			t.Fatal(err)
		}
		if comment.ID == 0 || comment.ArticleID != b.second.ID {
			t.Errorf("CreateRelated left the comment %+v, want its ID and article_id %d", comment, b.second.ID)
		}

		profile := Profile{Bio: "Pest"}
		if err := model.CreateRelated(ctx, &b.nuno, "profile", &profile); err != nil || profile.UserID != b.nuno.ID {
			t.Errorf("CreateRelated of a has_one profile returned %v and %+v, want user_id %d", err, profile, b.nuno.ID)
		}

		// authored matches author_email with the user's email, not an ID.
		authored := Article{UserID: b.taylor.ID, Title: "By email"}
		if err := model.CreateRelated(ctx, &b.nuno, "authored", &authored); err != nil || authored.AuthorEmail != b.nuno.Email {
			t.Errorf("CreateRelated through a local_key returned %v and author_email %q, want %q", err, authored.AuthorEmail, b.nuno.Email)
		}

		laravel := Tag{Name: "laravel"}
		if err := model.CreateRelated(ctx, &b.second, "tags", &laravel); err != nil || laravel.ID == 0 {
			t.Fatalf("CreateRelated of a tag returned %v and %+v", err, laravel)
		}
		got, err := model.Related[Tag](&b.second, "tags").Pluck[string](ctx, "name")
		if diff := cmp.Diff([]string{"laravel"}, got); err != nil || diff != "" {
			t.Errorf("Second's tags after CreateRelated differ (%v) (-want +got):\n%s", err, diff)
		}
		label := Tag{Name: "label"}
		if err := model.CreateRelated(ctx, &b.second, "labels", &label); err != nil {
			t.Fatal(err)
		}
		labelIDs, err := db.Table("modeltest_labels").On(conn).Where("post_id", "=", b.second.ID).Pluck[int64](ctx, "label_id")
		if err != nil || !slices.Equal(labelIDs, []int64{label.ID}) {
			t.Errorf("the join table the tag names holds %v (%v), want the new label %d", labelIDs, err, label.ID)
		}

		comments := []Comment{{UserID: b.taylor.ID, Body: "One"}, {UserID: b.nuno.ID, Body: "Two"}}
		if err := model.CreateManyRelated(ctx, &b.guest, "comments", comments); err != nil {
			t.Fatal(err)
		}
		if comments[0].ArticleID != b.guest.ID || comments[1].ArticleID != b.guest.ID || comments[1].ID == 0 {
			t.Errorf("CreateManyRelated left %+v, want both on Guest", comments)
		}
		if diff := cmp.Diff([]string{"comment First!", "tag laravel", "tag label", "comment One", "comment Two"}, heard); diff != "" {
			t.Errorf("the Created events differ (-want +got):\n%s", diff)
		}

		// When the join row can't be inserted, the tag rolls back with it,
		// and its event is discarded.
		heard = nil
		if _, err := conn.Exec(ctx, "drop table modeltest_labels"); err != nil {
			t.Fatal(err)
		}
		lost := Tag{Name: "lost"}
		if err := model.CreateRelated(ctx, &b.hello, "labels", &lost); err == nil {
			t.Fatal("CreateRelated without its join table succeeded")
		}
		if exists, err := model.Query[Tag]().Where("name", "=", "lost").Exists(ctx); err != nil || exists || len(heard) != 0 {
			t.Errorf("after a failed join row, the tag exists: %v (%v), and heard %v, want neither", exists, err, heard)
		}

		if err := model.CreateRelated(ctx, &Article{}, "comments", &Comment{}); err == nil || !strings.Contains(err.Error(), "model.Create") {
			t.Errorf("CreateRelated on an article without an ID returned %v, want an error that says to create it", err)
		}
	})
}

func TestJoinRowTimestampsAreSetWhenTheJoinRowDeclaresThem(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		b := related(t, conn)
		type stamps struct {
			CreatedAt *time.Time
			UpdatedAt *time.Time
		}
		stampsOf := func(article *Article, tag int64) stamps {
			t.Helper()
			row, err := db.Table("article_tag").On(conn).Select("created_at", "updated_at").Where("article_id", "=", article.ID).Where("tag_id", "=", tag).First[stamps](ctx)
			if err != nil {
				t.Fatal(err)
			}
			return row
		}
		start := time.Now().UTC().Truncate(time.Second)
		isNow := func(at *time.Time) bool {
			return at != nil && !at.Before(start) && at.Before(time.Now().Add(2*time.Second))
		}
		past := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

		// A relationship whose field holds plain tags declares no timestamps.
		if err := model.Attach(ctx, &b.second, "tags", b.golang.ID); err != nil {
			t.Fatal(err)
		}
		if got := stampsOf(&b.second, b.golang.ID); got.CreatedAt != nil || got.UpdatedAt != nil {
			t.Errorf("Attach through tags stamped %+v, want no timestamps", got)
		}

		if err := model.Attach(ctx, &b.second, "stamped", b.rust.ID); err != nil {
			t.Fatal(err)
		}
		if got := stampsOf(&b.second, b.rust.ID); !isNow(got.CreatedAt) || !isNow(got.UpdatedAt) {
			t.Errorf("Attach through stamped stamped %+v, want both now", got)
		}

		// A value the write is given wins over the current time.
		err := model.AttachWith(ctx, &b.second, "stamped", map[int64]db.Values{b.php.ID: {"created_at": past, "updated_at": past}})
		if got := stampsOf(&b.second, b.php.ID); err != nil || !got.CreatedAt.Equal(past) || !got.UpdatedAt.Equal(past) {
			t.Errorf("AttachWith with timestamps stamped %+v (%v), want both %v", got, err, past)
		}

		if err := model.UpdateJoinRow(ctx, &b.second, "stamped", b.php.ID, db.Values{"pinned": true}); err != nil {
			t.Fatal(err)
		}
		if got := stampsOf(&b.second, b.php.ID); !got.CreatedAt.Equal(past) || !isNow(got.UpdatedAt) {
			t.Errorf("UpdateJoinRow stamped %+v, want created_at kept at %v and updated_at now", got, past)
		}

		// SyncWith stamps the row it keeps and changes, and the row it inserts.
		if err := model.UpdateJoinRow(ctx, &b.second, "stamped", b.php.ID, db.Values{"updated_at": past}); err != nil {
			t.Fatal(err)
		}
		_, err = model.SyncWith(ctx, &b.hello, "stamped", map[int64]db.Values{b.golang.ID: {"note": "Kept"}, b.php.ID: nil})
		if got := stampsOf(&b.hello, b.golang.ID); err != nil || got.CreatedAt != nil || !isNow(got.UpdatedAt) {
			t.Errorf("SyncWith stamped the kept row %+v (%v), want only updated_at now", got, err)
		}
		if got := stampsOf(&b.hello, b.php.ID); !isNow(got.CreatedAt) || !isNow(got.UpdatedAt) {
			t.Errorf("SyncWith stamped the new row %+v, want both now", got)
		}

		if _, err := model.Toggle(ctx, &b.guest, "stamped", []int64{b.rust.ID}); err != nil {
			t.Fatal(err)
		}
		if got := stampsOf(&b.guest, b.rust.ID); !isNow(got.CreatedAt) || !isNow(got.UpdatedAt) {
			t.Errorf("Toggle stamped %+v, want both now", got)
		}

		laravel := Tag{Name: "laravel"}
		if err := model.CreateRelated(ctx, &b.guest, "stamped", &laravel); err != nil {
			t.Fatal(err)
		}
		if got := stampsOf(&b.guest, laravel.ID); !isNow(got.CreatedAt) || !isNow(got.UpdatedAt) {
			t.Errorf("CreateRelated stamped %+v, want both now", got)
		}

		loaded, err := model.Related[StampedTag](&b.guest, "stamped").Find(ctx, laravel.ID)
		if err != nil || !isNow(&loaded.Join.CreatedAt) || !isNow(loaded.Join.UpdatedAt) {
			t.Errorf("reading the stamped join row returned %+v (%v), want both timestamps now", loaded.Join, err)
		}
	})
}

type Section struct {
	ID       int64
	ParentID *int64
	Name     string

	Children []Section `model:"has_many,foreign_key=parent_id"`
}

func (Section) TableName() string { return "modeltest_sections" }

func TestOrderBySortsByASubqueryOrARelationshipCount(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		users, err := model.Query[User]().OrderByCountDesc("articles").OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor", "Abigail", "Nuno"}, titlesOf(users, userName)); diff != "" {
			t.Errorf("users by articles, most first (-want +got):\n%s", diff)
		}
		articles, err := model.Query[Article]().OrderByCount("tags").Limit(2).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Second", "Guest"}, titlesOf(articles, articleTitle)); diff != "" {
			t.Errorf("the two articles with the fewest tags (-want +got):\n%s", diff)
		}
		popular, err := model.Query[User]().OrderByCountDesc("popular_articles").OrderByDesc("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor", "Nuno", "Abigail"}, titlesOf(popular, userName)); diff != "" {
			t.Errorf("users by popular articles, which the scope counts (-want +got):\n%s", diff)
		}

		topVotes := db.Table("modeltest_articles").SelectRaw("max(votes)").WhereColumn("modeltest_articles.user_id", "=", "modeltest_users.id")
		writers := model.Query[User]().Has("articles")
		for _, order := range []struct {
			query *model.Builder[User]
			want  []string
		}{
			{writers.OrderBySub(topVotes), []string{"Abigail", "Taylor"}},
			{writers.OrderBySubDesc(topVotes), []string{"Taylor", "Abigail"}},
		} {
			users, err := order.query.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(order.want, titlesOf(users, userName)); diff != "" {
				t.Errorf("writers by their top article's votes (-want +got):\n%s", diff)
			}
		}

		// A section's children are sections too, in the same table.
		for _, statement := range []string{"drop table if exists modeltest_sections", "create table modeltest_sections (id bigint primary key, parent_id bigint null, name varchar(255) not null)"} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		books, music := int64(1), int64(2)
		for _, c := range []Section{{ID: books, Name: "Books"}, {ID: music, Name: "Music"}, {ID: 3, ParentID: &music, Name: "Jazz"}, {ID: 4, ParentID: &music, Name: "Rock"}, {ID: 5, ParentID: &books, Name: "Poetry"}} {
			if err := model.Create(ctx, &c); err != nil {
				t.Fatal(err)
			}
		}
		sections, err := model.Query[Section]().OrderByCountDesc("children").OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Music", "Books", "Jazz", "Poetry", "Rock"}, titlesOf(sections, func(c Section) string { return c.Name })); diff != "" {
			t.Errorf("sections by children, most first (-want +got):\n%s", diff)
		}
	})
}

// titlesOf returns each model's name, in the order of models.
func titlesOf[M any](models []M, name func(M) string) []string {
	out := make([]string, len(models))
	for i, m := range models {
		out[i] = name(m)
	}

	return out
}

func TestWhereRelationFiltersBySingleRelatedCondition(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		related(t, conn)

		// WhereRelation / WhereRelationEq on HasMany, dotted paths, and BelongsToMany.
		popular, err := model.Query[User]().WhereRelation("articles", "votes", ">", 20).OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor"}, titlesOf(popular, userName)); diff != "" {
			t.Errorf("WhereRelation articles votes > 20 (-want +got):\n%s", diff)
		}

		byTitle, err := model.Query[User]().WhereRelationEq("articles", "title", "Guest").OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail"}, titlesOf(byTitle, userName)); diff != "" {
			t.Errorf("WhereRelationEq articles title = Guest (-want +got):\n%s", diff)
		}

		dotted, err := model.Query[User]().WhereRelationEq("articles.tags", "name", "rust").OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor"}, titlesOf(dotted, userName)); diff != "" {
			t.Errorf("WhereRelationEq dotted articles.tags (-want +got):\n%s", diff)
		}

		// OrWhereRelation / OrWhereRelationEq.
		orMatched, err := model.Query[User]().
			WhereEq("name", "Nuno").
			OrWhereRelation("articles", "votes", ">", 20).
			OrderBy("name").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Nuno", "Taylor"}, titlesOf(orMatched, userName)); diff != "" {
			t.Errorf("OrWhereRelation (-want +got):\n%s", diff)
		}

		orEq, err := model.Query[User]().
			WhereEq("name", "Nuno").
			OrWhereRelationEq("articles", "title", "Guest").
			OrderBy("name").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Nuno"}, titlesOf(orEq, userName)); diff != "" {
			t.Errorf("OrWhereRelationEq (-want +got):\n%s", diff)
		}

		// WhereDoesntHaveRelation / WhereDoesntHaveRelationEq / OrWhereDoesntHaveRelation*.
		withoutPopular, err := model.Query[User]().WhereDoesntHaveRelation("articles", "votes", ">", 20).OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Nuno"}, titlesOf(withoutPopular, userName)); diff != "" {
			t.Errorf("WhereDoesntHaveRelation (-want +got):\n%s", diff)
		}

		withoutGuest, err := model.Query[User]().WhereDoesntHaveRelationEq("articles", "title", "Guest").OrderBy("name").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Nuno", "Taylor"}, titlesOf(withoutGuest, userName)); diff != "" {
			t.Errorf("WhereDoesntHaveRelationEq (-want +got):\n%s", diff)
		}

		orDoesntHave, err := model.Query[User]().
			WhereEq("name", "Taylor").
			OrWhereDoesntHaveRelation("articles", "votes", ">", 20).
			OrderBy("name").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Nuno", "Taylor"}, titlesOf(orDoesntHave, userName)); diff != "" {
			t.Errorf("OrWhereDoesntHaveRelation (-want +got):\n%s", diff)
		}

		orDoesntHaveEq, err := model.Query[User]().
			WhereEq("name", "Abigail").
			OrWhereDoesntHaveRelationEq("articles", "title", "Guest").
			OrderBy("name").
			Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Nuno", "Taylor"}, titlesOf(orDoesntHaveEq, userName)); diff != "" {
			t.Errorf("OrWhereDoesntHaveRelationEq (-want +got):\n%s", diff)
		}

		// BelongsToMany join-row column qualification also works without ambiguity.
		rustArticles, err := model.Query[Article]().WhereRelationEq("tags", "name", "rust").OrderBy("title").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Hello"}, titlesOf(rustArticles, articleTitle)); diff != "" {
			t.Errorf("WhereRelationEq on belongs_to_many (-want +got):\n%s", diff)
		}
	})
}
