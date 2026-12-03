package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/internal/scope"
	"go.laravel.com/numeric"
	"go.laravel.com/pagination"
	"go.laravel.com/str"
)

var drivers = []db.Driver{postgres.Driver, mysql.Driver, sqlite.Driver}

// each runs test on SQLite in memory, and on PostgreSQL, MySQL, and MariaDB's
// dialect when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are set. The
// MariaDB run uses LARAVEL_TEST_MARIADB_URL's server when it's set, and the
// MySQL server otherwise, which accepts MariaDB's upsert syntax.
// Each run starts with a users table and a posts table holding three rows.
func each(t *testing.T, test func(t *testing.T, conn *db.DB)) {
	t.Helper()

	mysqlURL := os.Getenv("LARAVEL_TEST_MYSQL_URL")
	mariadbURL := os.Getenv("LARAVEL_TEST_MARIADB_URL")
	if mariadbURL == "" {
		mariadbURL = strings.Replace(mysqlURL, "mysql://", "mariadb://", 1)
	}
	urls := []struct{ name, url string }{
		{"sqlite", "sqlite::memory:"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", mysqlURL},
		{"mariadb", mariadbURL},
	}

	for _, u := range urls {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}

			conn, err := db.Open(db.Config{URL: u.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			ctx := conn.Context(t.Context())
			for _, statement := range schema(conn.Dialect()) {
				if _, err := conn.Exec(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}

			id := insert(t, conn, "dbtest_users", db.Values{"name": "Taylor", "email": "taylor@laravel.com"})
			insert(t, conn, "dbtest_posts", db.Values{"user_id": id, "title": "Hello", "votes": 12, "published_at": published})
			insert(t, conn, "dbtest_posts", db.Values{"user_id": id, "title": "Popular", "votes": 99, "published_at": published})
			insert(t, conn, "dbtest_posts", db.Values{"user_id": id, "title": "Draft", "votes": 500})

			test(t, conn)
		})
	}
}

var published = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

func insert(t *testing.T, conn *db.DB, table string, values db.Values) int64 {
	t.Helper()

	id, err := db.Table(table).On(conn).InsertGetID(t.Context(), values)
	if err != nil {
		t.Fatal(err)
	}

	return id
}

func schema(dialect db.Dialect) []string {
	id, ref, timestamp := "integer primary key autoincrement", "integer", "datetime"
	switch dialect {
	case db.Postgres:
		id, ref, timestamp = "bigserial primary key", "bigint", "timestamp(0)"
	case db.MySQL, db.MariaDB:
		id, ref, timestamp = "bigint unsigned auto_increment primary key", "bigint unsigned", "datetime"
	}

	return []string{
		"drop table if exists dbtest_posts",
		"drop table if exists dbtest_users",
		"create table dbtest_users (id " + id + ", name varchar(255) not null, email varchar(255) not null unique)",
		"create table dbtest_posts (id " + id + ", user_id " + ref + " not null references dbtest_users (id), title varchar(255) not null, body text, votes integer not null default 0, published_at " + timestamp + " null)",
	}
}

type Post struct {
	ID          int64
	UserID      int64
	Title       string
	Body        *string
	Votes       int64
	PublishedAt *time.Time
}

func TestRawQueriesBindQuestionMarksOnEveryDatabase(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		titles, err := db.Select[string](ctx, "select title from dbtest_posts where votes > ? and title <> ? order by votes", 10, "Draft")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Hello", "Popular"}, titles); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}

		// A ? inside quotes isn't a placeholder.
		if count, err := db.SelectOne[int64](ctx, "select count(*) from dbtest_posts where title <> 'why?' and votes > ?", 10); err != nil || count != 3 {
			t.Errorf("counted %d (%v), want 3", count, err)
		}

		// ?? is a literal question mark, such as PostgreSQL's jsonb ? operator.
		if conn.Dialect() == db.Postgres {
			if has, err := db.SelectOne[bool](ctx, `select '{"a": 1}'::jsonb ?? ?`, "a"); err != nil || !has {
				t.Errorf("jsonb ?? returned %v (%v), want true", has, err)
			}
		}
	})
}

func TestRowsScanIntoStructsBySnakeCaseColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		posts, err := db.Table("dbtest_posts").On(conn).OrderBy("id").Get[Post](t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(posts) != 3 {
			t.Fatalf("got %d posts, want 3", len(posts))
		}

		hello, draft := posts[0], posts[2]
		if hello.Title != "Hello" || hello.Votes != 12 || hello.UserID == 0 || hello.Body != nil {
			t.Errorf("Hello scanned as %+v", hello)
		}
		if hello.PublishedAt == nil || !hello.PublishedAt.Equal(published) {
			t.Errorf("Hello's published_at is %v, want %v", hello.PublishedAt, published)
		}
		if draft.PublishedAt != nil {
			t.Errorf("the draft's null published_at scanned as %v, want nil", draft.PublishedAt)
		}

		type Renamed struct {
			Heading string `db:"title"`
			Skipped string `db:"-"`
		}
		renamed, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Popular").First[Renamed](t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if renamed.Heading != "Popular" || renamed.Skipped != "" {
			t.Errorf("scanned %+v, want the db tag's column only", renamed)
		}

		type Embedded struct {
			post
			*Counts
		}
		embedded, err := db.Table("dbtest_posts").On(conn).OrderBy("id").Get[Embedded](t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(embedded) != 3 || embedded[1].ID != posts[1].ID || embedded[1].Title != "Popular" || embedded[1].Counts == nil || embedded[1].Votes != 99 {
			t.Errorf("scanned %+v, want the embedded structs' columns", embedded)
		}
	})
}

func TestAFieldWithoutAColumnFailsAQueryThatReadsEveryColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		type Misspelled struct {
			ID      int64
			Title   string
			Heading string
		}

		_, err := db.Table("dbtest_posts").On(conn).OrderBy("id").Get[Misspelled](t.Context())
		if err == nil || !strings.Contains(err.Error(), "dbtest_posts has no column heading for Misspelled.Heading") {
			t.Errorf("select * into a struct with an extra field returned %v, want an error naming the field", err)
		}
		_, err = db.Table("dbtest_posts").On(conn).Select("dbtest_posts.*").Where("title", "=", "Hello").First[Misspelled](t.Context())
		if err == nil || !strings.Contains(err.Error(), "Misspelled.Heading") {
			t.Errorf("select posts.* into a struct with an extra field returned %v, want an error naming the field", err)
		}

		if rows, err := db.Table("dbtest_posts").On(conn).Select("id", "title").OrderBy("id").Get[Misspelled](t.Context()); err != nil || len(rows) != 3 || rows[0].Title != "Hello" {
			t.Errorf("a select that names its columns returned %+v (%v), want the rows with Heading left empty", rows, err)
		}
		if row, err := conn.SelectOne[Misspelled](t.Context(), "select * from dbtest_posts where title = ?", "Hello"); err != nil || row.Title != "Hello" {
			t.Errorf("raw SQL returned %+v (%v), want the row with Heading left empty", row, err)
		}
	})
}

func TestLimitPerLimitsEachGroupOfRows(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		// Hello and Popular share a published_at, and Draft has none.
		top := db.Table("dbtest_posts").On(conn).OrderByDesc("votes").Limit(1).LimitPer("published_at")

		titles, err := top.Pluck[string](ctx, "title")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(titles)
		if diff := cmp.Diff([]string{"Draft", "Popular"}, titles); diff != "" {
			t.Errorf("the most voted post of each group differs (-want +got):\n%s", diff)
		}
		if count, err := top.Count(ctx); err != nil || count != 2 {
			t.Errorf("Count returned %d (%v), want 2", count, err)
		}

		second, err := db.Table("dbtest_posts").On(conn).OrderByDesc("votes").Offset(1).LimitPer("published_at").Get[post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(second) != 1 || second[0].Title != "Hello" {
			t.Errorf("the posts after each group's first are %+v, want Hello", second)
		}
	})
}

func TestDistinctLimitPerDeduplicatesBeforeRanking(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_post_tags", func(table *db.Blueprint) {
			table.ID()
			table.BigInteger("post_id")
			table.String("tag")
		})

		taylor, err := db.Table("dbtest_users").On(conn).Where("name", "=", "Taylor").Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		abigail := insert(t, conn, "dbtest_users", db.Values{"name": "Abigail", "email": "abigail@laravel.com"})

		hello, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Hello").Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		popular, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Popular").Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		draft, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Draft").Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		archived := insert(t, conn, "dbtest_posts", db.Values{"user_id": taylor, "title": "Archived", "votes": 5})
		intro := insert(t, conn, "dbtest_posts", db.Values{"user_id": abigail, "title": "Intro", "votes": 30})
		deep := insert(t, conn, "dbtest_posts", db.Values{"user_id": abigail, "title": "Deep", "votes": 80})
		notes := insert(t, conn, "dbtest_posts", db.Values{"user_id": abigail, "title": "Notes", "votes": 10})

		err = db.Table("dbtest_post_tags").On(conn).Insert(ctx,
			db.Values{"post_id": popular, "tag": "go"},
			db.Values{"post_id": popular, "tag": "orm"},
			db.Values{"post_id": hello, "tag": "go"},
			db.Values{"post_id": hello, "tag": "orm"},
			db.Values{"post_id": draft, "tag": "draft"},
			db.Values{"post_id": archived, "tag": "go"},
			db.Values{"post_id": deep, "tag": "go"},
			db.Values{"post_id": deep, "tag": "orm"},
			db.Values{"post_id": intro, "tag": "go"},
			db.Values{"post_id": intro, "tag": "orm"},
			db.Values{"post_id": notes, "tag": "orm"},
		)
		if err != nil {
			t.Fatal(err)
		}

		byUser := func(posts []Post) map[int64][]string {
			got := map[int64][]string{}
			for _, p := range posts {
				got[p.UserID] = append(got[p.UserID], p.Title)
			}
			return got
		}

		base := db.Table("dbtest_posts").On(conn).
			Join("dbtest_post_tags", "dbtest_post_tags.post_id", "=", "dbtest_posts.id").
			WhereIn("dbtest_post_tags.tag", []string{"go", "orm"}).
			Distinct().
			OrderByDesc("dbtest_posts.votes").
			LimitPer("dbtest_posts.user_id")

		topTwo := base.Select("dbtest_posts.*").Limit(2)
		posts, err := topTwo.Get[Post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		wantTopTwo := map[int64][]string{
			taylor:  {"Popular", "Hello"},
			abigail: {"Deep", "Intro"},
		}
		if diff := cmp.Diff(wantTopTwo, byUser(posts)); diff != "" {
			t.Errorf("Distinct + LimitPer with Select(table.*) differs (-want +got):\n%s", diff)
		}

		// Leaving Select empty defaults to the base table's columns.
		defaultSelect, err := base.Limit(2).Get[Post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(wantTopTwo, byUser(defaultSelect)); diff != "" {
			t.Errorf("Distinct + LimitPer without Select differs (-want +got):\n%s", diff)
		}

		// Offset and Limit work per group over deduplicated rows.
		wantAfterFirst := map[int64][]string{
			taylor:  {"Hello", "Archived"},
			abigail: {"Intro", "Notes"},
		}
		for _, tc := range []struct {
			name  string
			query *db.Query
		}{
			{"offset and limit", base.Select("dbtest_posts.*").Offset(1).Limit(2)},
			{"offset only", base.Select("dbtest_posts.*").Offset(1)},
		} {
			got, err := tc.query.Get[Post](ctx)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if diff := cmp.Diff(wantAfterFirst, byUser(got)); diff != "" {
				t.Errorf("%s differs (-want +got):\n%s", tc.name, diff)
			}
		}

		if zero, err := base.Select("dbtest_posts.*").Limit(0).Get[Post](ctx); err != nil || len(zero) != 0 {
			t.Errorf("Limit(0) returned %+v (%v), want empty slice", zero, err)
		}

		// Pluck, Value, Exists, Count, and Sum operate on the deduplicated top-N rows.
		for _, col := range []string{"dbtest_posts.title", "title"} {
			plucked, err := topTwo.Pluck[string](ctx, col)
			if err != nil {
				t.Fatalf("Pluck(%q): %v", col, err)
			}
			slices.Sort(plucked)
			if diff := cmp.Diff([]string{"Deep", "Hello", "Intro", "Popular"}, plucked); diff != "" {
				t.Errorf("Pluck(%q) differs (-want +got):\n%s", col, diff)
			}
		}
		firstTitle, err := topTwo.Value[string](ctx, "dbtest_posts.title")
		if err != nil || (firstTitle != "Popular" && firstTitle != "Deep") {
			t.Errorf("Value returned %q (%v), want one of the rank-1 posts (Popular or Deep)", firstTitle, err)
		}
		if _, err := base.Select("dbtest_posts.*").Limit(0).Value[string](ctx, "dbtest_posts.title"); !db.IsNotFound(err) {
			t.Errorf("Value with Limit(0) returned %v, want NotFoundError", err)
		}
		if title, err := base.Select("dbtest_posts.*").Value[string](ctx, "dbtest_posts.title"); err != nil || title != "Popular" {
			t.Errorf("Value without Limit/Offset returned %q (%v), want Popular", title, err)
		}

		if ok, err := topTwo.Exists(ctx); err != nil || !ok {
			t.Errorf("Exists returned %v (%v), want true", ok, err)
		}
		if ok, err := base.Select("dbtest_posts.*").Limit(0).Exists(ctx); err != nil || ok {
			t.Errorf("Exists with Limit(0) returned %v (%v), want false", ok, err)
		}
		if ok, err := base.Select("dbtest_posts.*").Offset(5).Exists(ctx); err != nil || ok {
			t.Errorf("Exists past all rows returned %v (%v), want false", ok, err)
		}
		if count, err := topTwo.Count(ctx); err != nil || count != 4 {
			t.Errorf("Count returned %d (%v), want 4", count, err)
		}
		if sum, err := topTwo.Sum[int64](ctx, "dbtest_posts.votes"); err != nil || sum != 221 {
			t.Errorf("Sum(votes) returned %d (%v), want 221", sum, err)
		}
		if sum, err := base.Limit(2).Sum[int64](ctx, "dbtest_posts.votes"); err != nil || sum != 221 {
			t.Errorf("Sum(votes) without explicit Select returned %d (%v), want 221", sum, err)
		}

		// Explicit columns with aliases resolve both by alias and by source column.
		type aliasedRow struct {
			ID     int64
			Author int64
			Title  string
			Score  int64
		}
		for _, tc := range []struct {
			name     string
			limitPer string
			orderBy  string
		}{
			{"by alias", "author", "score"},
			{"by source", "dbtest_posts.user_id", "dbtest_posts.votes"},
		} {
			rows, err := db.Table("dbtest_posts").On(conn).
				Join("dbtest_post_tags", "dbtest_post_tags.post_id", "=", "dbtest_posts.id").
				WhereIn("dbtest_post_tags.tag", []string{"go", "orm"}).
				Select("dbtest_posts.id", "dbtest_posts.user_id as author", "dbtest_posts.title", "dbtest_posts.votes as score").
				Distinct().
				OrderByDesc(tc.orderBy).
				Limit(2).
				LimitPer(tc.limitPer).
				Get[aliasedRow](ctx)
			if err != nil {
				t.Fatalf("explicit columns (%s): %v", tc.name, err)
			}
			got := map[int64][]string{}
			for _, r := range rows {
				got[r.Author] = append(got[r.Author], r.Title)
			}
			if diff := cmp.Diff(wantTopTwo, got); diff != "" {
				t.Errorf("explicit columns (%s) differ (-want +got):\n%s", tc.name, diff)
			}
		}

		// Duplicate output column names across joined tables are renamed inside the
		// derived table and still resolve when qualified.
		dupTitles, err := db.Table("dbtest_posts").On(conn).
			Join("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id").
			Join("dbtest_post_tags", "dbtest_post_tags.post_id", "=", "dbtest_posts.id").
			WhereIn("dbtest_post_tags.tag", []string{"go", "orm"}).
			Select("dbtest_posts.id", "dbtest_users.id", "dbtest_posts.title", "dbtest_posts.votes").
			Distinct().
			OrderByDesc("dbtest_posts.votes").
			Limit(2).
			LimitPer("dbtest_users.id").
			Pluck[string](ctx, "dbtest_posts.title")
		if err != nil {
			t.Fatalf("duplicate output column names: %v", err)
		}
		slices.Sort(dupTitles)
		if diff := cmp.Diff([]string{"Deep", "Hello", "Intro", "Popular"}, dupTitles); diff != "" {
			t.Errorf("duplicate output column names differ (-want +got):\n%s", diff)
		}

		// GroupBy, Having, and SelectRaw aliases work with Distinct + LimitPer.
		grouped, err := db.Table("dbtest_posts").On(conn).
			Join("dbtest_post_tags", "dbtest_post_tags.post_id", "=", "dbtest_posts.id").
			WhereIn("dbtest_post_tags.tag", []string{"go", "orm"}).
			Select("dbtest_posts.id", "dbtest_posts.user_id", "dbtest_posts.title").
			SelectRaw("count(*) as tag_count").
			GroupBy("dbtest_posts.id", "dbtest_posts.user_id", "dbtest_posts.title").
			HavingRaw("count(*) >= ?", 2).
			Distinct().
			OrderByDesc("tag_count").
			OrderByDesc("dbtest_posts.id").
			Limit(1).
			LimitPer("dbtest_posts.user_id").
			Get[Post](ctx)
		if err != nil {
			t.Fatalf("GroupBy + Having + SelectRaw: %v", err)
		}
		if diff := cmp.Diff(map[int64][]string{taylor: {"Popular"}, abigail: {"Deep"}}, byUser(grouped)); diff != "" {
			t.Errorf("GroupBy + Having + SelectRaw differs (-want +got):\n%s", diff)
		}

		// TableSub with Distinct + LimitPer resolves from the subquery alias.
		type subPost struct {
			ID     int64
			UserID int64
			Title  string
			Votes  int
		}
		sub := db.Table("dbtest_posts").On(conn).
			Join("dbtest_post_tags", "dbtest_post_tags.post_id", "=", "dbtest_posts.id").
			WhereIn("dbtest_post_tags.tag", []string{"go", "orm"}).
			Select("dbtest_posts.id", "dbtest_posts.user_id", "dbtest_posts.title", "dbtest_posts.votes")
		fromSub, err := db.TableSub(sub, "tagged_posts").On(conn).
			Distinct().
			OrderByDesc("votes").
			Limit(2).
			LimitPer("user_id").
			Get[subPost](ctx)
		if err != nil {
			t.Fatalf("TableSub: %v", err)
		}
		gotSub := map[int64][]string{}
		for _, p := range fromSub {
			gotSub[p.UserID] = append(gotSub[p.UserID], p.Title)
		}
		if diff := cmp.Diff(wantTopTwo, gotSub); diff != "" {
			t.Errorf("TableSub differs (-want +got):\n%s", diff)
		}
	})
}

func TestDistinctLimitPerJSONPaths(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_json_items", func(table *db.Blueprint) {
			table.ID()
			table.Integer("group_id")
			table.String("name")
			table.JSONB("meta")
		})
		create(t, conn, "dbtest_json_tags", func(table *db.Blueprint) {
			table.ID()
			table.BigInteger("item_id")
			table.String("tag")
		})

		low := insert(t, conn, "dbtest_json_items", db.Values{"group_id": 1, "name": "low", "meta": `{"score": 3, "tag": "alpha"}`})
		high := insert(t, conn, "dbtest_json_items", db.Values{"group_id": 1, "name": "high", "meta": `{"score": 12, "tag": "beta"}`})
		other := insert(t, conn, "dbtest_json_items", db.Values{"group_id": 2, "name": "other", "meta": `{"score": 7, "tag": "gamma"}`})
		if err := db.Table("dbtest_json_tags").On(conn).Insert(ctx,
			db.Values{"item_id": high, "tag": "a"},
			db.Values{"item_id": high, "tag": "b"},
			db.Values{"item_id": low, "tag": "a"},
			db.Values{"item_id": low, "tag": "b"},
			db.Values{"item_id": other, "tag": "a"},
		); err != nil {
			t.Fatal(err)
		}

		// MariaDB keeps JSON as text, so it sorts 12 before 3.
		if conn.Dialect() != db.MariaDB {
			got, err := db.Table("dbtest_json_items").On(conn).
				Join("dbtest_json_tags", "dbtest_json_tags.item_id", "=", "dbtest_json_items.id").
				Select("dbtest_json_items.*").
				Distinct().
				OrderByDesc("dbtest_json_items.meta->score").
				Limit(1).
				LimitPer("dbtest_json_items.group_id").
				Pluck[string](ctx, "dbtest_json_items.name")
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			if diff := cmp.Diff([]string{"high", "other"}, got); diff != "" {
				t.Errorf("JSON path order differs (-want +got):\n%s", diff)
			}
		}

		// Aliased JSON path resolves without selecting the base JSON column.
		aliased, err := db.Table("dbtest_json_items").On(conn).
			Join("dbtest_json_tags", "dbtest_json_tags.item_id", "=", "dbtest_json_items.id").
			Select("dbtest_json_items.group_id", "dbtest_json_items.name", "dbtest_json_items.meta->tag as tag").
			Distinct().
			OrderByDesc("dbtest_json_items.meta->tag").
			Limit(1).
			LimitPer("dbtest_json_items.group_id").
			Pluck[string](ctx, "dbtest_json_items.name")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(aliased)
		if diff := cmp.Diff([]string{"high", "other"}, aliased); diff != "" {
			t.Errorf("aliased JSON path order differs (-want +got):\n%s", diff)
		}

		// Pluck extracts a JSON path from the deduplicated rows when the base column is selected.
		tags, err := db.Table("dbtest_json_items").On(conn).
			Join("dbtest_json_tags", "dbtest_json_tags.item_id", "=", "dbtest_json_items.id").
			Select("dbtest_json_items.*").
			Distinct().
			OrderByDesc("dbtest_json_items.name").
			Limit(1).
			LimitPer("dbtest_json_items.group_id").
			Pluck[string](ctx, "dbtest_json_items.meta->tag")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(tags)
		if diff := cmp.Diff([]string{"alpha", "gamma"}, tags); diff != "" {
			t.Errorf("Pluck JSON path differs (-want +got):\n%s", diff)
		}
	})
}

func TestDistinctLimitPerRejectsUnresolvableColumns(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "sqlite::memory:"}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	ctx := conn.Context(t.Context())
	cases := []struct {
		name  string
		query *db.Query
		want  string
	}{
		{
			name: "partition column not selected",
			query: db.Table("posts").On(conn).
				Select("posts.id", "posts.votes").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "doesn't select it",
		},
		{
			name: "order column not selected",
			query: db.Table("posts").On(conn).
				Select("posts.id", "posts.user_id").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "doesn't select it",
		},
		{
			name: "raw order expression",
			query: db.Table("posts").On(conn).
				Select("posts.*").
				Distinct().
				OrderByRaw("votes desc").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "orders by columns only",
		},
		{
			name: "random order",
			query: db.Table("posts").On(conn).
				Select("posts.*").
				Distinct().
				InRandomOrder().
				Limit(2).
				LimitPer("posts.user_id"),
			want: "orders by columns only",
		},
		{
			name: "bare star with join",
			query: db.Table("posts").On(conn).
				Join("post_tags", "post_tags.post_id", "=", "posts.id").
				Select("*").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "unambiguously",
		},
		{
			name: "multiple wildcards",
			query: db.Table("posts").On(conn).
				Join("users", "users.id", "=", "posts.user_id").
				Select("posts.*", "users.*").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "unambiguously",
		},
		{
			name: "ambiguous unqualified column across joined tables",
			query: db.Table("posts").On(conn).
				Join("users", "users.id", "=", "posts.user_id").
				Select("posts.id", "users.id", "posts.votes").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("id"),
			want: "unambiguously",
		},
		{
			name: "wildcard collides with named column",
			query: db.Table("posts").On(conn).
				Join("users", "users.id", "=", "posts.user_id").
				Select("posts.*", "users.id").
				Distinct().
				OrderByDesc("posts.votes").
				Limit(2).
				LimitPer("posts.id"),
			want: "unambiguously",
		},
		{
			name: "unaliased json path",
			query: db.Table("posts").On(conn).
				Select("posts.user_id", "posts.meta->score").
				Distinct().
				OrderByDesc("posts.meta->score").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "JSON path has no alias",
		},
		{
			name: "invalid json path",
			query: db.Table("posts").On(conn).
				Select("posts.*").
				Distinct().
				OrderByDesc("posts.meta->").
				Limit(2).
				LimitPer("posts.user_id"),
			want: "JSON path",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := tc.query.ToSQL(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got error %v, want error containing %q", err, tc.want)
			}
		})
	}

	unselectedPluck := db.Table("posts").On(conn).
		Select("posts.id", "posts.user_id", "posts.votes").
		Distinct().
		OrderByDesc("posts.votes").
		Limit(2).
		LimitPer("posts.user_id")
	if _, err := unselectedPluck.Pluck[string](ctx, "posts.title"); err == nil || !strings.Contains(err.Error(), "doesn't select it") {
		t.Errorf("Pluck of unselected column returned %v, want not-selected error", err)
	}
	if _, err := unselectedPluck.Value[string](ctx, "posts.title"); err == nil || !strings.Contains(err.Error(), "doesn't select it") {
		t.Errorf("Value of unselected column returned %v, want not-selected error", err)
	}
}

type post struct {
	ID    int64
	Title string
}

type Counts struct {
	Votes int64
}

func TestMissingRowsAreNotFoundErrors(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		_, err := db.Table("dbtest_posts").On(conn).Find[Post](t.Context(), 999_999)

		notFound, ok := errors.AsType[*db.NotFoundError](err)
		if !ok || notFound.StatusCode() != 404 || notFound.Table != "dbtest_posts" {
			t.Fatalf("got %v, want a NotFoundError for dbtest_posts", err)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Error("errors.Is doesn't match the NotFoundError with sql.ErrNoRows")
		}
		if !db.IsNotFound(err) {
			t.Error("db.IsNotFound didn't match *db.NotFoundError")
		}
		if !db.IsNotFound(fmt.Errorf("load post: %w", err)) {
			t.Error("db.IsNotFound didn't match wrapped *db.NotFoundError")
		}
		if !db.IsNotFound(sql.ErrNoRows) {
			t.Error("db.IsNotFound didn't match sql.ErrNoRows")
		}
		if db.IsNotFound(nil) || db.IsNotFound(errors.New("other")) {
			t.Error("db.IsNotFound matched nil or an unrelated error")
		}

		_, err = db.Table("dbtest_posts").On(conn).Where("votes", ">", 0).Sole[Post](t.Context())
		if _, ok := errors.AsType[*db.MultipleRowsError](err); !ok {
			t.Errorf("Sole over three rows returned %v, want a MultipleRowsError", err)
		}
	})
}

func TestTheBuilderFiltersOrdersAndAggregates(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)

		titles, err := posts.
			WhereNotNull("published_at").
			WhereGroup(func(q *db.Query) *db.Query {
				return q.Where("votes", ">", 50).OrWhere("title", "like", "Hel%")
			}).
			OrderByDesc("votes").
			Pluck[string](ctx, "title")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Popular", "Hello"}, titles); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}

		counts := map[string]*db.Query{
			"published":      posts.Where("published_at", "<>", nil),
			"drafts":         posts.Where("published_at", "=", nil),
			"in":             posts.WhereIn("title", []string{"Hello", "Draft"}),
			"empty in":       posts.WhereIn("title", []string{}),
			"empty not in":   posts.WhereNotIn("title", []string{}),
			"between":        posts.WhereBetween("votes", 12, 99),
			"raw between":    posts.WhereBetween("votes", db.Raw("? + 2", 10), db.Raw("?", 99)),
			"raw in":         posts.WhereIn("votes", []any{db.Raw("? * 4", 3), 500}),
			"subquery":       posts.WhereIn("user_id", db.Table("dbtest_users").On(conn).Select("id").Where("name", "=", "Taylor")),
			"offset only":    posts.OrderBy("id").Offset(1),
			"limit, offset":  posts.OrderBy("id").Limit(2).Offset(2),
			"limit zero":     posts.Limit(0),
			"limit negative": posts.Limit(-1),
			"limit, grouped": posts.Select("user_id").GroupBy("user_id"),
		}
		want := map[string]int{"published": 2, "drafts": 1, "in": 2, "empty in": 0, "empty not in": 3, "between": 2, "raw between": 2, "raw in": 2, "subquery": 3, "offset only": 2, "limit, offset": 1, "limit zero": 0, "limit negative": 0, "limit, grouped": 1}
		for name, q := range counts {
			count, err := q.Count(ctx)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if count != want[name] {
				t.Errorf("%s: counted %d, want %d", name, count, want[name])
			}
		}

		none, err := posts.OrderBy("id").Limit(0).Pluck[string](ctx, "title")
		if err != nil || len(none) != 0 {
			t.Errorf("Limit(0) read %v (%v), want no rows", none, err)
		}

		total, err := posts.WhereNotNull("published_at").Sum[int64](ctx, "votes")
		if err != nil || total != 111 {
			t.Errorf("sum is %d (%v), want 111", total, err)
		}
		total, err = posts.Where("votes", ">", 1000).Sum[int64](ctx, "votes")
		if err != nil || total != 0 {
			t.Errorf("sum of no rows is %d (%v), want 0", total, err)
		}
		highest, err := posts.Where("votes", ">", 1000).Max[*int64](ctx, "votes")
		if err != nil || highest != nil {
			t.Errorf("max of no rows is %v (%v), want nil", highest, err)
		}

		type authorRow struct {
			Name  string
			Title string
		}
		authors, err := db.Table("dbtest_posts as p").On(conn).
			Join("dbtest_users as u", "u.id", "=", "p.user_id").
			Select("u.name", "p.title").
			Where("p.votes", "=", 99).
			Get[authorRow](ctx)
		if err != nil || len(authors) != 1 || authors[0].Name != "Taylor" || authors[0].Title != "Popular" {
			t.Errorf("join returned %+v (%v)", authors, err)
		}

		exists, err := posts.Where("title", "=", "Draft").Exists(ctx)
		if err != nil || !exists {
			t.Errorf("Exists is %v (%v), want true", exists, err)
		}

		if _, err := posts.Where("votes", "drop table", 1).Count(ctx); err == nil || !strings.Contains(err.Error(), "isn't an operator") {
			t.Errorf("an unknown operator returned %v, want an error naming it", err)
		}

		// PostgreSQL types the parameter as the integer column's type, so
		// the value must not lose its fraction on the way there.
		if below, err := posts.Where("votes", "<", 12.5).Count(ctx); err == nil && below != 1 {
			t.Errorf("votes < 12.5 counted %d, want 1 or an error", below)
		}
	})
}

func TestFindAndChunkingKeepTheQuerysOrWhere(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		unpopular := db.Table("dbtest_posts").On(conn).Where("votes", "<", 50).OrWhere("votes", ">", 400)

		var titles []string
		for page, err := range unpopular.ChunkByID[Post](ctx, 1, "id") {
			if err != nil {
				t.Fatal(err)
			}
			if len(titles) > 3 {
				t.Fatalf("chunking read %v and more, want Hello and Draft", titles)
			}
			titles = append(titles, page[0].Title)
		}
		if diff := cmp.Diff([]string{"Hello", "Draft"}, titles); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}

		popular, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Popular").First[Post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		found, err := unpopular.Find[Post](ctx, popular.ID)
		if _, ok := errors.AsType[*db.NotFoundError](err); !ok {
			t.Errorf("Find of a row the query doesn't match returned %q (%v), want a NotFoundError", found.Title, err)
		}
	})
}

func TestTheBuilderWrites(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		users := db.Table("dbtest_users").On(conn)

		if err := users.Insert(ctx, db.Values{"name": "Abigail", "email": "abigail@laravel.com"}, db.Values{"name": "Jess", "email": "jess@laravel.com"}); err != nil {
			t.Fatal(err)
		}

		inserted, err := users.InsertOrIgnore(ctx, db.Values{"name": "Again", "email": "jess@laravel.com"}, db.Values{"name": "Nuno", "email": "nuno@laravel.com"})
		if err != nil || inserted != 1 {
			t.Errorf("InsertOrIgnore inserted %d (%v), want 1", inserted, err)
		}

		err = users.Insert(ctx, db.Values{"name": "Duplicate", "email": "taylor@laravel.com"})
		if !db.IsUniqueViolation(err) {
			t.Errorf("a duplicate email returned %v, want a unique violation", err)
		}

		_, err = users.Upsert(ctx, []db.Values{
			{"name": "Taylor Otwell", "email": "taylor@laravel.com"},
			{"name": "Mohamed", "email": "mohamed@laravel.com"},
		}, []string{"email"}, []string{"name"})
		if err != nil {
			t.Fatal(err)
		}
		names, err := users.OrderBy("email").Pluck[string](ctx, "name")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Jess", "Mohamed", "Nuno", "Taylor Otwell"}, names); diff != "" {
			t.Errorf("names after the upsert differ (-want +got):\n%s", diff)
		}

		_, err = users.Upsert(ctx, []db.Values{{"name": "Ignored", "email": "taylor@laravel.com"}}, []string{"email"}, []string{})
		if err != nil {
			t.Errorf("an upsert with nothing to update returned %v", err)
		}
		name, err := users.Where("email", "=", "taylor@laravel.com").Value[string](ctx, "name")
		if err != nil || name != "Taylor Otwell" {
			t.Errorf("after an upsert with nothing to update, the name is %q (%v), want Taylor Otwell", name, err)
		}

		changed, err := users.Where("email", "=", "jess@laravel.com").Update(ctx, db.Values{"name": "Jess"})
		if err != nil || changed != 1 {
			t.Errorf("an update that writes the row's own values counted %d (%v), want 1", changed, err)
		}

		posts := db.Table("dbtest_posts").On(conn)
		changed, err = posts.Where("title", "=", "Hello").Update(ctx, db.Values{"votes": db.Raw("votes * ?", 2), "body": "Hi"})
		if err != nil || changed != 1 {
			t.Fatalf("Update changed %d (%v), want 1", changed, err)
		}
		if _, err := posts.Where("title", "=", "Hello").Increment(ctx, "votes", 1); err != nil {
			t.Fatal(err)
		}
		hello, err := posts.Where("title", "=", "Hello").First[Post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if hello.Votes != 25 || hello.Body == nil || *hello.Body != "Hi" {
			t.Errorf("Hello is %+v after the update, want 25 votes and a body", hello)
		}

		if _, err := posts.OrderBy("id").Limit(1).Delete(ctx); err == nil {
			t.Error("a delete with a limit ran, want an error")
		}
		deleted, err := posts.Where("published_at", "=", nil).Delete(ctx)
		if err != nil || deleted != 1 {
			t.Errorf("Delete deleted %d (%v), want 1", deleted, err)
		}
	})
}

func TestUpdatesSetColumnsNamedWithTheirTable(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)
		if _, err := posts.Where("dbtest_posts.title", "=", "Hello").Update(ctx, db.Values{"dbtest_posts.votes": 1}); err != nil {
			t.Fatal(err)
		}
		aliased := db.Table("dbtest_posts as p").On(conn).Where("p.title", "=", "Popular")
		if _, err := aliased.Increment(ctx, "p.votes", 1); err != nil {
			t.Fatal(err)
		}
		votes, err := posts.OrderBy("id").Pluck[int64](ctx, "votes")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]int64{1, 100, 500}, votes); diff != "" {
			t.Errorf("votes differ (-want +got):\n%s", diff)
		}

		create(t, conn, "dbtest_options", func(table *db.Blueprint) {
			table.ID()
			table.JSON("options")
		})
		options := db.Table("dbtest_options as o").On(conn)
		if err := options.Insert(ctx, db.Values{"options": `{"theme": "dark", "size": 3}`}); err != nil {
			t.Fatal(err)
		}
		if _, err := options.Update(ctx, db.Values{"o.options->size": 4, "options->theme": "light"}); err != nil {
			t.Fatal(err)
		}
		type optionRow struct {
			Theme string
			Size  int64
		}
		got, err := options.Select("options->theme as theme", "options->size as size").Get[optionRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]optionRow{{"light", 4}}, got); diff != "" {
			t.Errorf("options differ (-want +got):\n%s", diff)
		}
	})
}

func TestChunkingByIDSurvivesDeletingTheRowsItReads(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		users := db.Table("dbtest_users").On(conn)
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			if err := users.Insert(ctx, db.Values{"name": name, "email": name + "@example.com"}); err != nil {
				t.Fatal(err)
			}
		}

		var pages [][]string
		for page, err := range users.Where("email", "like", "%@example.com").ChunkByID[struct {
			ID   int64
			Name string
		}](ctx, 2, "id") {
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, user := range page {
				names = append(names, user.Name)
				if _, err := users.Where("id", "=", user.ID).Delete(ctx); err != nil {
					t.Fatal(err)
				}
			}
			pages = append(pages, names)
		}
		if diff := cmp.Diff([][]string{{"a", "b"}, {"c", "d"}, {"e"}}, pages); diff != "" {
			t.Errorf("pages differ (-want +got):\n%s", diff)
		}
	})
}

func TestChunkingAJoinedQueryByAQualifiedKey(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).
			Join("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id").
			Select("dbtest_posts.id", "dbtest_posts.title", "dbtest_users.name")
		type row struct {
			ID    int64
			Title string
			Name  string
		}

		var titles []string
		for page, err := range posts.ChunkByIDDesc[row](ctx, 2, "dbtest_posts.id") {
			if err != nil {
				t.Fatal(err)
			}
			for _, post := range page {
				titles = append(titles, post.Title)
			}
		}
		for post, err := range posts.LazyByID[row](ctx, 2, "dbtest_posts.id") {
			if err != nil {
				t.Fatal(err)
			}
			titles = append(titles, post.Title)
		}
		if diff := cmp.Diff([]string{"Draft", "Popular", "Hello", "Hello", "Popular", "Draft"}, titles); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}
	})
}

// joinedAuthors gives Popular and Draft an author whose ID, 50, no post
// has, and returns the posts joined with their authors, so a joined row
// holds the post's id and the author's id under the same name.
func joinedAuthors(t *testing.T, conn *db.DB) *db.Query {
	t.Helper()
	ctx := conn.Context(t.Context())
	if err := db.Table("dbtest_users").Insert(ctx, db.Values{"id": 50, "name": "Abigail", "email": "abigail@laravel.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Table("dbtest_posts").Where("id", ">", 1).Update(ctx, db.Values{"user_id": 50}); err != nil {
		t.Fatal(err)
	}

	return db.Table("dbtest_posts").On(conn).Join("dbtest_users", "dbtest_users.id", "=", "dbtest_posts.user_id")
}

func TestPagingAJoinedQueryReadsTheOrderedTablesColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		joined := joinedAuthors(t, conn)

		pages := func(seq iter.Seq2[[]Post, error]) [][]string {
			var got [][]string
			for posts, err := range seq {
				if err != nil {
					t.Fatal(err)
				}
				if got = append(got, postTitles(posts)); len(got) > 3 {
					break
				}
			}
			return got
		}
		for _, c := range []struct {
			name string
			seq  iter.Seq2[[]Post, error]
			want [][]string
		}{
			{"ascending", joined.ChunkByID[Post](ctx, 2, "dbtest_posts.id"), [][]string{{"Hello", "Popular"}, {"Draft"}}},
			{"descending", joined.ChunkByIDDesc[Post](ctx, 2, "dbtest_posts.id"), [][]string{{"Draft", "Popular"}, {"Hello"}}},
			{"bounded descending", joined.Limit(2).ChunkByIDDesc[Post](ctx, 1, "dbtest_posts.id"), [][]string{{"Draft"}, {"Popular"}}},
			{"selected columns", joined.Select("dbtest_posts.title", "dbtest_posts.id", "dbtest_users.id").ChunkByID[Post](ctx, 2, "dbtest_posts.id"), [][]string{{"Hello", "Popular"}, {"Draft"}}},
		} {
			if diff := cmp.Diff(c.want, pages(c.seq)); diff != "" {
				t.Errorf("%s pages differ (-want +got):\n%s", c.name, diff)
			}
		}

		for _, c := range []struct {
			name   string
			query  *db.Query
			first  []string
			next   map[string]any
			second []string
		}{
			{"every column", joined.OrderBy("dbtest_posts.id"), []string{"Hello", "Popular"}, map[string]any{"dbtest_posts.id": int64(2)}, []string{"Draft"}},
			// The author's id isn't the Post's ID, though its name is.
			{"another table's column", joined.Select("dbtest_posts.*").OrderByDesc("dbtest_users.id").OrderBy("dbtest_posts.id"),
				[]string{"Popular", "Draft"}, map[string]any{"dbtest_users.id": int64(50), "dbtest_posts.id": int64(3)}, []string{"Hello"}},
		} {
			first, err := c.query.CursorPaginate[Post](ctx, pagination.Page{Size: 2})
			if err != nil {
				t.Fatal(err)
			}
			next, err := pagination.ParseCursor(first.NextCursor().String())
			if err != nil {
				t.Fatal(err)
			}
			second, err := c.query.CursorPaginate[Post](ctx, pagination.Page{Size: 2, Cursor: next})
			if err != nil {
				t.Fatal(err)
			}
			back, err := c.query.CursorPaginate[Post](ctx, pagination.Page{Size: 2, Cursor: second.PreviousCursor()})
			if err != nil {
				t.Fatal(err)
			}
			got := [][]string{postTitles(first.Items()), postTitles(second.Items()), postTitles(back.Items())}
			if diff := cmp.Diff([][]string{c.first, c.second, c.first}, got); diff != "" || !cmp.Equal(c.next, next.Values) || !back.OnFirstPage() {
				t.Errorf("%s: pages differ (-want +got):\n%s\nnext cursor %v, want %v; back on the first page: %v", c.name, diff, next.Values, c.next, back.OnFirstPage())
			}
		}
	})
}

func TestAggregatesOfJoinedRowsReadTheNamedTablesColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		joined := joinedAuthors(t, conn)
		both := joined.Select("dbtest_posts.id", "dbtest_users.id")

		for _, c := range []struct {
			name string
			got  func() (int64, error)
			want int64
		}{
			{"distinct max of an aliased column", func() (int64, error) {
				return joined.Select("dbtest_posts.id", "dbtest_users.id as author").Distinct().Max[int64](ctx, "dbtest_users.id")
			}, 50},
			{"limited max", func() (int64, error) {
				return joined.Select("dbtest_posts.id", "dbtest_users.id as author").OrderBy("dbtest_posts.id").Limit(2).Max[int64](ctx, "dbtest_users.id")
			}, 50},
			{"distinct sum beside the other table's column", func() (int64, error) {
				return joined.Select("dbtest_posts.id", "dbtest_posts.votes as post_votes", "dbtest_users.id").Distinct().Sum[int64](ctx, "dbtest_posts.votes")
			}, 611},
			{"distinct max of a column both tables name", func() (int64, error) {
				return both.Distinct().Max[int64](ctx, "dbtest_users.id")
			}, 50},
			{"distinct max of every column", func() (int64, error) { return joined.Distinct().Max[int64](ctx, "dbtest_users.id") }, 50},
			{"distinct count of a column both tables name", func() (int64, error) {
				n, err := both.Distinct().Count(ctx)
				return int64(n), err
			}, 3},
			{"distinct count of every column", func() (int64, error) {
				n, err := joined.Distinct().Count(ctx)
				return int64(n), err
			}, 3},
			{"distinct paginator's total", func() (int64, error) {
				page, err := both.Distinct().OrderBy("dbtest_posts.id").Paginate[Post](ctx, pagination.Page{Size: 1})
				if err != nil {
					return 0, err
				}
				return int64(page.Total()), nil
			}, 3},
		} {
			if got, err := c.got(); err != nil || got != c.want {
				t.Errorf("%s = %d (%v), want %d", c.name, got, err, c.want)
			}
		}

		unioned := both.Where("dbtest_posts.id", "=", 1).UnionAll(both.Where("dbtest_posts.id", ">", 1))
		union := unioned.OrderBy("dbtest_posts.id")
		authors, err := union.Pluck[int64](ctx, "dbtest_users.id")
		if err != nil || !cmp.Equal(authors, []int64{1, 50, 50}) {
			t.Errorf("a union's authors = %v (%v), want [1 50 50]", authors, err)
		}
		last, err := unioned.OrderByDesc("dbtest_posts.id").Value[int64](ctx, "dbtest_users.id")
		if err != nil || last != 50 {
			t.Errorf("a union's author = %d (%v), want 50", last, err)
		}
		if most, err := union.Max[int64](ctx, "dbtest_users.id"); err != nil || most != 50 {
			t.Errorf("a union's largest author = %d (%v), want 50", most, err)
		}

		// Distinct rows of every column keep the posts that share votes.
		if _, err := db.Table("dbtest_posts").Where("title", "=", "Draft").Update(ctx, db.Values{"votes": 12}); err != nil {
			t.Fatal(err)
		}
		if sum, err := joined.Distinct().Sum[int64](ctx, "dbtest_posts.votes"); err != nil || sum != 123 {
			t.Errorf("the distinct joined rows' votes = %d (%v), want 123", sum, err)
		}
	})
}

func TestReadingAColumnTheRowsLackFails(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		// Pluck and Value read only the column, so a select alias is gone.
		scored := db.Table("dbtest_posts").On(conn).Select("title", "votes as score")

		if scores, err := scored.Pluck[string](ctx, "score"); err == nil {
			t.Errorf("Pluck of a missing column = %q, want an error", scores)
		}
		if score, err := scored.Value[string](ctx, "score"); err == nil {
			t.Errorf("Value of a missing column = %q, want an error", score)
		}
	})
}

func TestCanceledSavepointDoesNotCommitItsWrites(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		for _, callbackFails := range []bool{true, false} {
			err := db.Transaction(ctx, func(outer context.Context) error {
				child, cancel := context.WithCancel(outer)
				defer cancel()
				err := db.Transaction(child, func(inner context.Context) error {
					if err := db.Table("dbtest_users").Insert(inner, db.Values{"name": "Transient", "email": "transient@example.com"}); err != nil {
						return err
					}
					cancel()
					if callbackFails {
						return inner.Err()
					}
					return nil
				})
				if !errors.Is(err, context.Canceled) {
					return fmt.Errorf("nested transaction returned %v, want context.Canceled", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if n, err := db.Table("dbtest_users").Count(ctx); err != nil || n != 1 {
				t.Fatalf("after canceled savepoint, callbackFails=%v: users = %d, %v; want original user only", callbackFails, n, err)
			}
		}

		// When a concurrent goroutine still holds the savepoint's level as the
		// child context cancels, Rollback must wait for it, roll back the
		// savepoint, and release the parent's level so the outer transaction
		// stays usable.
		err := db.Transaction(ctx, func(outer context.Context) error {
			child, cancel := context.WithCancel(outer)
			defer cancel()
			done := make(chan struct{})
			err := db.Transaction(child, func(inner context.Context) error {
				if err := db.Table("dbtest_users").Insert(inner, db.Values{"name": "Transient", "email": "transient@example.com"}); err != nil {
					return err
				}
				held := make(chan struct{})
				go func() {
					defer close(done)
					// Use an uncanceled cursor context so database/sql's
					// awaitDone doesn't close MySQL's TCP connection while the
					// cursor is still open.
					for _, err := range db.Table("dbtest_users").Select("name").Cursor[string](db.Concurrent(context.WithoutCancel(inner))) {
						if err != nil {
							return
						}
						close(held)
						<-inner.Done()
						time.Sleep(20 * time.Millisecond)
						return
					}
				}()
				<-held
				cancel()
				return inner.Err()
			})
			<-done
			if !errors.Is(err, context.Canceled) {
				return fmt.Errorf("nested transaction returned %v, want context.Canceled", err)
			}
			n, err := db.Table("dbtest_users").Count(outer)
			if err != nil {
				return fmt.Errorf("outer query after canceled savepoint failed: %w", err)
			}
			if n != 1 {
				return fmt.Errorf("outer sees %d users after canceled savepoint, want 1", n)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestTransactionsCommitRollBackAndNestAsSavepoints(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		titles := func(conn *db.DB) []string {
			titles, err := db.Table("dbtest_posts").On(conn).OrderBy("id").Pluck[string](ctx, "title")
			if err != nil {
				t.Fatal(err)
			}
			return titles
		}
		rename := func(conn *db.DB, from, to string) error {
			_, err := db.Table("dbtest_posts").On(conn).Where("title", "=", from).Update(ctx, db.Values{"title": to})
			return err
		}

		failed := errors.New("failed")
		err := db.Transaction(ctx, func(ctx context.Context) error {
			if err := rename(db.From(ctx), "Hello", "Hi"); err != nil {
				return err
			}
			inner := db.Transaction(ctx, func(ctx context.Context) error {
				if err := rename(db.From(ctx), "Draft", "Gone"); err != nil {
					return err
				}
				return failed
			})
			if !errors.Is(inner, failed) {
				t.Errorf("the savepoint returned %v, want its callback's error", inner)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Hi", "Popular", "Draft"}, titles(conn)); diff != "" {
			t.Errorf("after a committed transaction with a failed savepoint (-want +got):\n%s", diff)
		}

		err = db.Transaction(ctx, func(ctx context.Context) error {
			if err := rename(db.From(ctx), "Hi", "Rolled back"); err != nil {
				return err
			}
			return failed
		})
		if err != failed {
			t.Errorf("the transaction returned %#v, want its callback's error itself", err)
		}

		func() {
			defer func() { _ = recover() }()
			_ = db.Transaction(ctx, func(ctx context.Context) error {
				_ = rename(db.From(ctx), "Hi", "Panicked")
				panic("boom")
			})
		}()
		if diff := cmp.Diff([]string{"Hi", "Popular", "Draft"}, titles(conn)); diff != "" {
			t.Errorf("after a failed and a panicking transaction (-want +got):\n%s", diff)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := rename(tx, "Hi", "Begun"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(titles(conn), "Begun") {
			t.Error("Rollback kept the transaction's write")
		}
	})
}

func TestWithinJoinsTheTransactionThatBeganOnTheConnection(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx, cancel := context.WithTimeout(conn.Context(t.Context()), 10*time.Second)
		defer cancel()
		if conn.Within(ctx) != conn {
			t.Error("outside a transaction, Within returned another connection")
		}

		other := open(t, "sqlite::memory:")
		derived := conn.WithMorphs()
		err := db.Transaction(derived.Context(ctx), func(ctx context.Context) error {
			if other.Within(ctx) != other {
				t.Error("Within joined a transaction that began on another connection")
			}
			if conn.Within(ctx) == conn {
				t.Error("Within missed a transaction that began on a shallow copy of the connection")
			}
			err := db.Transaction(ctx, func(ctx context.Context) error {
				return db.Table("dbtest_users").On(conn.Within(ctx)).Insert(ctx, db.Values{"name": "Within", "email": "within@example.com"})
			})
			if err != nil {
				return err
			}
			return errors.New("roll back")
		})
		if err == nil || err.Error() != "roll back" {
			t.Fatal(err)
		}

		if count, err := db.Table("dbtest_users").On(conn).Where("name", "=", "Within").Count(ctx); err != nil || count != 0 {
			t.Errorf("%d rows that Within wrote outlived the rollback, %v, want none", count, err)
		}

		// Under RefreshDatabase, stores hold the outer AsCommitted transaction
		// while the application uses a WithMorphs copy of it.
		outer, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = outer.Rollback(ctx) }()
		storeConn := outer.AsCommitted()
		appConn := storeConn.WithMorphs()
		err = db.Transaction(appConn.Context(ctx), func(ctx context.Context) error {
			if err := db.Table("dbtest_users").On(storeConn.Within(ctx)).Insert(ctx, db.Values{"name": "Nested", "email": "nested@example.com"}); err != nil {
				return err
			}
			return errors.New("roll back savepoint")
		})
		if err == nil || err.Error() != "roll back savepoint" {
			t.Fatal(err)
		}
		if count, err := db.Table("dbtest_users").On(appConn).Where("name", "=", "Nested").Count(ctx); err != nil || count != 0 {
			t.Errorf("%d rows that Within wrote in a savepoint outlived its rollback, %v, want none", count, err)
		}
	})
}

func TestStatementSavepointsCommitsAfterAHandledFailedStatement(t *testing.T) {
	url := os.Getenv("LARAVEL_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("LARAVEL_TEST_POSTGRES_URL isn't set")
	}
	conn, err := db.Open(db.Config{URL: url, StatementSavepoints: true}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx := conn.Context(t.Context())
	if err := conn.Schema().DropIfExists(ctx, "dbtest_guarded"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Schema().Create(ctx, "dbtest_guarded", func(table *db.Blueprint) {
		table.Integer("id").Primary()
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), "dbtest_guarded") })

	err = db.Transaction(ctx, func(ctx context.Context) error {
		if err := db.Table("dbtest_guarded").Insert(ctx, db.Values{"id": 1}); err != nil {
			return err
		}
		dupErr := db.Table("dbtest_guarded").Insert(ctx, db.Values{"id": 1})
		if !db.IsUniqueViolation(dupErr) {
			return fmt.Errorf("duplicate insert returned %v, want UniqueViolation", dupErr)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("commit after handled failure returned %v", err)
	}

	if count, err := db.Table("dbtest_guarded").Count(ctx); err != nil || count != 1 {
		t.Errorf("rows committed = %d (%v), want 1", count, err)
	}
}

func TestAQueryOnAnEndedTransactionSaysTheWorkOutlivedIt(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		count := func(ctx context.Context) error {
			_, err := db.Table("dbtest_posts").Count(ctx)
			return err
		}

		var committed, released, rolledBack context.Context
		err := db.Transaction(ctx, func(ctx context.Context) error {
			committed = ctx
			if err := db.Transaction(ctx, func(ctx context.Context) error {
				released = ctx
				return nil
			}); err != nil {
				return err
			}
			if err := count(released); !errors.Is(err, db.ErrTransactionEnded) {
				t.Errorf("a query on a released savepoint returned %v, want ErrTransactionEnded", err)
			}
			return count(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Transaction(ctx, func(ctx context.Context) error {
			rolledBack = ctx
			return errors.New("declined")
		})

		for name, leaked := range map[string]context.Context{"committed": committed, "rolled back": rolledBack} {
			if err := count(leaked); !errors.Is(err, db.ErrTransactionEnded) {
				t.Errorf("a query on a %s transaction returned %v, want ErrTransactionEnded", name, err)
			}
			if err := count(db.Outside(leaked)); err != nil {
				t.Errorf("a query outside a %s transaction returned %v, want it to run on the connection", name, err)
			}
		}
	})
}

func TestOnlyTheOutermostTransactionRetriesADeadlock(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		attempts := 0
		deadlock := func(context.Context) error {
			attempts++
			return &db.QueryError{SQL: "update dbtest_posts set votes = 1", Err: errors.New("deadlock"), Failure: db.Deadlock}
		}

		if err := db.TransactionWithAttempts(ctx, 3, deadlock); db.FailureOf(err) != db.Deadlock || attempts != 3 {
			t.Errorf("the transaction ran %d times and returned %v, want 3 runs and the deadlock", attempts, err)
		}

		// MySQL rolls back the whole transaction on a deadlock, so a
		// savepoint that ran again would write outside any transaction.
		attempts = 0
		err := db.Transaction(ctx, func(ctx context.Context) error {
			return db.TransactionWithAttempts(ctx, 3, deadlock)
		})
		if db.FailureOf(err) != db.Deadlock || attempts != 1 {
			t.Errorf("the savepoint ran %d times and returned %v, want 1 run and the deadlock", attempts, err)
		}
	})
}

func TestSkipLockedClaimsRowsThatNoOtherTransactionLocked(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		if conn.Dialect() == db.SQLite {
			t.Skip("SQLite has no row locks")
		}
		ctx := conn.Context(t.Context())
		posts := func(tx *db.DB) *db.Query {
			return db.Table("dbtest_posts").On(tx).OrderBy("id")
		}

		worker, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer worker.Rollback(ctx)
		if claimed, err := posts(worker).SkipLocked().First[Post](ctx); err != nil || claimed.Title != "Hello" {
			t.Fatalf("the first worker claimed %q (%v), want Hello", claimed.Title, err)
		}

		other, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Rollback(ctx)
		if next, err := posts(other).SkipLocked().First[Post](ctx); err != nil || next.Title != "Popular" {
			t.Errorf("the second worker claimed %q (%v), want Popular, past the locked Hello", next.Title, err)
		}
		if _, err := posts(other).NoWait().First[Post](ctx); db.FailureOf(err) != db.LockTimeout {
			t.Errorf("NoWait on the locked Hello returned %v, want a LockTimeout failure", err)
		}
	})
}

func TestToSQLWritesEachDialect(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"postgres://postgres@127.0.0.1/app", `select "u"."name" from "users" as "u" where "u"."votes" > $1 and "u"."email" like $2 order by "u"."name" asc limit 10 offset 5 for update`},
		{"mysql://root@127.0.0.1/app", "select `u`.`name` from `users` as `u` where `u`.`votes` > ? and `u`.`email` like ? order by `u`.`name` asc limit 10 offset 5 for update"},
		{"sqlite::memory:", `select "u"."name" from "users" as "u" where "u"."votes" > ? and "u"."email" like ? order by "u"."name" asc limit 10 offset 5`},
	}

	for _, c := range cases {
		conn, err := db.Open(db.Config{URL: c.url}, drivers...)
		if err != nil {
			t.Fatal(err)
		}
		sql, args, err := db.Table("users as u").On(conn).
			Select("u.name").
			Where("u.votes", ">", 100).
			Where("u.email", "LIKE", "%@laravel.com").
			OrderBy("u.name").
			Limit(10).
			Offset(5).
			LockForUpdate().
			ToSQL(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if sql != c.want {
			t.Errorf("%s:\ngot  %s\nwant %s", conn.Dialect(), sql, c.want)
		}
		if diff := cmp.Diff([]any{100, "%@laravel.com"}, args); diff != "" {
			t.Errorf("args differ (-want +got):\n%s", diff)
		}
		_ = conn.Close()
	}
}

func TestDistinctLimitPerToSQLWritesEachDialect(t *testing.T) {
	t.Run("joined table wildcard", func(t *testing.T) {
		cases := []struct {
			url  string
			want string
		}{
			{
				"postgres://postgres@127.0.0.1/app",
				`select * from (select laravel_distinct.*, row_number() over (partition by "laravel_distinct"."user_id" order by "laravel_distinct"."votes" desc) as laravel_row from (select distinct "p".* from "posts" as "p" inner join "post_tags" as "pt" on "pt"."post_id" = "p"."id" where "pt"."tag" in ($1, $2)) as laravel_distinct) as laravel_table where laravel_row > 1 and laravel_row <= 3 order by laravel_row`,
			},
			{
				"mysql://root@127.0.0.1/app",
				"select * from (select laravel_distinct.*, row_number() over (partition by `laravel_distinct`.`user_id` order by `laravel_distinct`.`votes` desc) as laravel_row from (select distinct `p`.* from `posts` as `p` inner join `post_tags` as `pt` on `pt`.`post_id` = `p`.`id` where `pt`.`tag` in (?, ?)) as laravel_distinct) as laravel_table where laravel_row > 1 and laravel_row <= 3 order by laravel_row",
			},
			{
				"mariadb://root@127.0.0.1/app",
				"select * from (select laravel_distinct.*, row_number() over (partition by `laravel_distinct`.`user_id` order by `laravel_distinct`.`votes` desc) as laravel_row from (select distinct `p`.* from `posts` as `p` inner join `post_tags` as `pt` on `pt`.`post_id` = `p`.`id` where `pt`.`tag` in (?, ?)) as laravel_distinct) as laravel_table where laravel_row > 1 and laravel_row <= 3 order by laravel_row",
			},
			{
				"sqlite::memory:",
				`select * from (select laravel_distinct.*, row_number() over (partition by "laravel_distinct"."user_id" order by "laravel_distinct"."votes" desc) as laravel_row from (select distinct "p".* from "posts" as "p" inner join "post_tags" as "pt" on "pt"."post_id" = "p"."id" where "pt"."tag" in (?, ?)) as laravel_distinct) as laravel_table where laravel_row > 1 and laravel_row <= 3 order by laravel_row`,
			},
		}

		for _, c := range cases {
			conn, err := db.Open(db.Config{URL: c.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			sql, args, err := db.Table("posts as p").On(conn).
				Join("post_tags as pt", "pt.post_id", "=", "p.id").
				WhereIn("pt.tag", []string{"go", "orm"}).
				Select("p.*").
				Distinct().
				OrderByDesc("p.votes").
				Offset(1).
				Limit(2).
				LimitPer("p.user_id").
				ToSQL(t.Context())
			if err != nil {
				t.Fatalf("%s: %v", conn.Dialect(), err)
			}
			if sql != c.want {
				t.Errorf("%s:\ngot  %s\nwant %s", conn.Dialect(), sql, c.want)
			}
			if diff := cmp.Diff([]any{"go", "orm"}, args); diff != "" {
				t.Errorf("%s args differ (-want +got):\n%s", conn.Dialect(), diff)
			}
			_ = conn.Close()
		}
	})

	t.Run("duplicate column names", func(t *testing.T) {
		cases := []struct {
			url  string
			want string
		}{
			{
				"postgres://postgres@127.0.0.1/app",
				`select "id", "laravel_column_1" as "id", "votes" from (select laravel_distinct.*, row_number() over (partition by "laravel_distinct"."laravel_column_1" order by "laravel_distinct"."votes" desc) as laravel_row from (select distinct "p"."id", "u"."id" as "laravel_column_1", "p"."votes" from "posts" as "p" inner join "users" as "u" on "u"."id" = "p"."user_id") as laravel_distinct) as laravel_table where laravel_row <= 2 order by laravel_row`,
			},
			{
				"mysql://root@127.0.0.1/app",
				"select `id`, `laravel_column_1` as `id`, `votes` from (select laravel_distinct.*, row_number() over (partition by `laravel_distinct`.`laravel_column_1` order by `laravel_distinct`.`votes` desc) as laravel_row from (select distinct `p`.`id`, `u`.`id` as `laravel_column_1`, `p`.`votes` from `posts` as `p` inner join `users` as `u` on `u`.`id` = `p`.`user_id`) as laravel_distinct) as laravel_table where laravel_row <= 2 order by laravel_row",
			},
			{
				"mariadb://root@127.0.0.1/app",
				"select `id`, `laravel_column_1` as `id`, `votes` from (select laravel_distinct.*, row_number() over (partition by `laravel_distinct`.`laravel_column_1` order by `laravel_distinct`.`votes` desc) as laravel_row from (select distinct `p`.`id`, `u`.`id` as `laravel_column_1`, `p`.`votes` from `posts` as `p` inner join `users` as `u` on `u`.`id` = `p`.`user_id`) as laravel_distinct) as laravel_table where laravel_row <= 2 order by laravel_row",
			},
			{
				"sqlite::memory:",
				`select "id", "laravel_column_1" as "id", "votes" from (select laravel_distinct.*, row_number() over (partition by "laravel_distinct"."laravel_column_1" order by "laravel_distinct"."votes" desc) as laravel_row from (select distinct "p"."id", "u"."id" as "laravel_column_1", "p"."votes" from "posts" as "p" inner join "users" as "u" on "u"."id" = "p"."user_id") as laravel_distinct) as laravel_table where laravel_row <= 2 order by laravel_row`,
			},
		}

		for _, c := range cases {
			conn, err := db.Open(db.Config{URL: c.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			sql, _, err := db.Table("posts as p").On(conn).
				Join("users as u", "u.id", "=", "p.user_id").
				Select("p.id", "u.id", "p.votes").
				Distinct().
				OrderByDesc("p.votes").
				Limit(2).
				LimitPer("u.id").
				ToSQL(t.Context())
			if err != nil {
				t.Fatalf("%s: %v", conn.Dialect(), err)
			}
			if sql != c.want {
				t.Errorf("%s:\ngot  %s\nwant %s", conn.Dialect(), sql, c.want)
			}
			_ = conn.Close()
		}
	})

	t.Run("json path order", func(t *testing.T) {
		cases := []struct {
			url  string
			want string
		}{
			{
				"postgres://postgres@127.0.0.1/app",
				`order by ("laravel_distinct"."meta"::jsonb->'score') desc`,
			},
			{
				"mysql://root@127.0.0.1/app",
				"order by json_extract(`laravel_distinct`.`meta`, '$.\"score\"') desc",
			},
			{
				"mariadb://root@127.0.0.1/app",
				"order by (case when json_type(json_extract(`laravel_distinct`.`meta`, '$.\"score\"')) = json_type('null') then null else json_unquote(json_extract(`laravel_distinct`.`meta`, '$.\"score\"')) end) desc",
			},
			{
				"sqlite::memory:",
				`order by json_extract("laravel_distinct"."meta", '$."score"') desc`,
			},
		}

		for _, c := range cases {
			conn, err := db.Open(db.Config{URL: c.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			sql, _, err := db.Table("posts as p").On(conn).
				Select("p.*").
				Distinct().
				OrderByDesc("p.meta->score").
				Limit(1).
				LimitPer("p.user_id").
				ToSQL(t.Context())
			if err != nil {
				t.Fatalf("%s: %v", conn.Dialect(), err)
			}
			if !strings.Contains(sql, c.want) {
				t.Errorf("%s:\ngot  %s\nwant substring %s", conn.Dialect(), sql, c.want)
			}
			_ = conn.Close()
		}
	})
}

func TestOpenNamesTheMissingDriver(t *testing.T) {
	_, err := db.Open(db.Config{URL: "mysql://root:secret@127.0.0.1/app"}, postgres.Driver)
	if err == nil || !strings.Contains(err.Error(), "add the driver for mysql to Options.Drivers") {
		t.Errorf("got %v, want an error naming the missing driver", err)
	}

	_, err = db.Open(db.Config{URL: "127.0.0.1/app"}, drivers...)
	if err == nil || !strings.Contains(err.Error(), "isn't a database URL") {
		t.Errorf("got %v, want an error about the URL", err)
	}
}

func TestConnectionFailuresLeaveOutTheSQL(t *testing.T) {
	type unreachable struct {
		name string
		url  string
		want db.Failure
	}
	cases := []unreachable{
		{"sqlite in a missing directory", "sqlite://" + t.TempDir() + "/missing/database.sqlite", db.ConnectionFailure},
	}
	for _, env := range []string{"LARAVEL_TEST_POSTGRES_URL", "LARAVEL_TEST_MYSQL_URL"} {
		u, err := url.Parse(os.Getenv(env))
		if err != nil || u.Host == "" {
			continue
		}
		missing, refused := *u, *u
		missing.Path = "/dbtest_missing"
		refused.Host = "127.0.0.1:1"
		cases = append(cases,
			unreachable{u.Scheme + " database that doesn't exist", missing.String(), db.MissingDatabase},
			unreachable{u.Scheme + " server that isn't listening", refused.String(), db.ConnectionFailure},
		)
	}

	for _, c := range cases {
		conn, err := db.Open(db.Config{URL: c.url}, drivers...)
		if err != nil {
			t.Fatal(err)
		}
		_, err = conn.Exec(t.Context(), "select 1")
		_ = conn.Close()

		if db.FailureOf(err) != c.want {
			t.Errorf("%s: failure %v from %v, want %v", c.name, db.FailureOf(err), err, c.want)
		}
		// pgx tries TLS first, which a server without it refuses before the
		// attempt that explains the failure.
		if err != nil && (strings.Contains(err.Error(), "(SQL:") || strings.Contains(err.Error(), "TLS")) {
			t.Errorf("%s: got %q, want the connection's error alone", c.name, err)
		}
	}
}

func TestQueriesWithoutADatabaseExplainWhy(t *testing.T) {
	// The bubble fails the test if Unavailable leaves a goroutine running.
	synctest.Test(t, func(t *testing.T) {
		conn := db.Unavailable(errors.New("set DATABASE_URL"))

		_, err := db.Table("posts").On(conn).Pluck[string](context.Background(), "title")
		if err == nil || err.Error() != "set DATABASE_URL" {
			t.Errorf("got %v, want the unavailable database's error", err)
		}

		// Code that sqlc generates reads one row through QueryRowContext.
		var count int
		err = conn.QueryRowContext(context.Background(), "select count(*) from posts").Scan(&count)
		if err == nil || !strings.Contains(err.Error(), "set DATABASE_URL") {
			t.Errorf("QueryRowContext returned %v, want the unavailable database's error", err)
		}
	})
}

func TestSQLiteResolvesRelativePathsAgainstTheBasePath(t *testing.T) {
	dir := t.TempDir()
	conn, err := db.Open(db.Config{URL: "sqlite:database.sqlite", BasePath: dir}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if _, err := conn.Exec(t.Context(), "create table notes (body text)"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/database.sqlite"); err != nil {
		t.Errorf("the database isn't in the base path: %v", err)
	}
}

func TestTimesInAnyLocationRoundTrip(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		chicago, err := time.LoadLocation("America/Chicago")
		if err != nil {
			t.Skip(err)
		}
		local := time.Date(2026, 11, 10, 9, 0, 0, 0, chicago)

		draft := db.Table("dbtest_posts").On(conn).Where("title", "=", "Draft")
		for _, value := range []any{local, &local, sql.NullTime{Time: local, Valid: true}} {
			if _, err := draft.Update(t.Context(), db.Values{"published_at": value}); err != nil {
				t.Fatal(err)
			}

			stored, err := draft.Value[time.Time](t.Context(), "published_at")
			if err != nil {
				t.Fatal(err)
			}
			if !stored.Equal(local) {
				t.Errorf("a %T stored %v, want %v", value, stored.UTC(), local.UTC())
			}

			// SQLite compares times as text, so every time must be written
			// in one location.
			within, err := draft.WhereBetween("published_at", local.Add(-time.Minute), local.Add(time.Minute)).Exists(t.Context())
			if err != nil || !within {
				t.Errorf("a %T isn't between a minute before and after it (%v)", value, err)
			}
		}
	})
}

func TestTimesCompareWithTimesThatSQLWrote(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		// Hand-written SQL and a column's CURRENT_TIMESTAMP default write a
		// time without a zone.
		if _, err := conn.Exec(ctx, "update dbtest_posts set published_at = '2026-11-10 15:00:00' where title = 'Draft'"); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
		posts := db.Table("dbtest_posts").On(conn)

		var equal, before []string
		equal, err := posts.Where("published_at", "=", at).Pluck[string](ctx, "title")
		if err != nil {
			t.Fatal(err)
		}
		before, err = posts.Where("published_at", "<", at).Where("title", "=", "Draft").Pluck[string](ctx, "title")
		if err != nil {
			t.Fatal(err)
		}
		if !cmp.Equal(equal, []string{"Draft"}) || len(before) != 0 {
			t.Errorf("published_at = %v matched %v and < matched %v, want [Draft] and none", at, equal, before)
		}
	})
}

func TestChunkingByIDReplacesTheQuerysOrder(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		var titles []string
		for page, err := range db.Table("dbtest_posts").On(conn).OrderByDesc("id").ChunkByID[Post](t.Context(), 2, "id") {
			if err != nil {
				t.Fatal(err)
			}
			for _, post := range page {
				titles = append(titles, post.Title)
			}
		}
		if diff := cmp.Diff([]string{"Hello", "Popular", "Draft"}, titles); diff != "" {
			t.Errorf("titles differ (-want +got):\n%s", diff)
		}
	})
}

func TestAfterCommitWaitsForTheOutermostCommit(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		var ran []string
		record := func(name string) func(context.Context) error {
			return func(context.Context) error {
				ran = append(ran, name)
				return nil
			}
		}
		failed := errors.New("failed")

		if err := db.AfterCommit(ctx, record("outside")); err != nil {
			t.Fatal(err)
		}
		if err := db.AfterCommit(ctx, func(context.Context) error { return failed }); !errors.Is(err, failed) {
			t.Errorf("outside a transaction, AfterCommit returned %v, want fn's error", err)
		}

		err := db.Transaction(ctx, func(ctx context.Context) error {
			if err := db.AfterCommit(ctx, record("outer")); err != nil {
				return err
			}
			if err := db.Transaction(ctx, func(ctx context.Context) error { return db.AfterCommit(ctx, record("released savepoint")) }); err != nil {
				return err
			}
			_ = db.Transaction(ctx, func(ctx context.Context) error {
				if err := db.AfterCommit(ctx, record("rolled-back savepoint")); err != nil {
					return err
				}
				return failed
			})
			if len(ran) != 1 {
				t.Errorf("before the commit, ran %v", ran)
			}
			return db.AfterCommit(ctx, record("after the savepoints"))
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Transaction(ctx, func(ctx context.Context) error {
			if err := db.AfterCommit(ctx, record("rolled-back transaction")); err != nil {
				return err
			}
			return failed
		})
		if diff := cmp.Diff([]string{"outside", "outer", "released savepoint", "after the savepoints"}, ran); diff != "" {
			t.Errorf("ran (-want +got):\n%s", diff)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db.AfterCommit(tx.Context(ctx), record("too late")); err == nil {
			t.Error("AfterCommit on a rolled-back transaction succeeded, want an error")
		}
	})
}

// reporter is an application that records what work after a commit
// reports.
type reporter struct{ reported []error }

func (r *reporter) Report(_ context.Context, err error) { r.reported = append(r.reported, err) }

func TestAfterCommitFailuresAreReportedFromTheCommittedTransaction(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		app := &reporter{}
		ctx := scope.With(conn.Context(t.Context()), app)
		failed := errors.New("the email failed")
		skipped := true

		err := db.Transaction(ctx, func(ctx context.Context) error {
			if _, err := db.Table("dbtest_posts").Where("title", "=", "Hello").Update(ctx, db.Values{"title": "Committed"}); err != nil {
				return err
			}
			if err := db.AfterCommit(ctx, func(context.Context) error { return failed }); err != nil {
				return err
			}
			return db.AfterCommit(ctx, func(context.Context) error {
				skipped = false
				return nil
			})
		})

		if err != nil {
			t.Fatalf("the transaction returned %v, want nil, since its data is committed", err)
		}
		if len(app.reported) != 1 {
			t.Fatalf("reported %v, want the email's error once", app.reported)
		}
		if afterCommit, ok := errors.AsType[*db.AfterCommitError](app.reported[0]); !ok || !errors.Is(afterCommit, failed) {
			t.Errorf("reported %v, want an *AfterCommitError with the email's error", app.reported[0])
		}
		if !skipped {
			t.Error("the work after the failure ran, want it skipped")
		}
		count, err := db.Table("dbtest_posts").On(conn).Where("title", "=", "Committed").Count(ctx)
		if err != nil || count != 1 {
			t.Errorf("found %d committed posts (%v), want the transaction's write kept", count, err)
		}
	})
}

func TestAfterCommitOnACommittedCopyRunsWhenItsSavepointsAreReleased(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		committed := tx.AsCommitted()

		ran := 0
		count := func(context.Context) error {
			ran++
			return nil
		}
		if err := db.AfterCommit(committed.Context(ctx), count); err != nil || ran != 1 {
			t.Errorf("AfterCommit on the copy ran %d times (%v), want once at once", ran, err)
		}
		err = db.Transaction(committed.Context(ctx), func(ctx context.Context) error {
			if err := db.AfterCommit(ctx, count); err != nil {
				return err
			}
			if ran != 1 {
				t.Errorf("in the savepoint, the work ran before its release")
			}
			return nil
		})
		if err != nil || ran != 2 {
			t.Errorf("after the savepoint, ran %d times (%v), want the work run at its release", ran, err)
		}
	})
}

func TestACommittedTransactionDoesntRetryWhenItsAfterCommitWorkDeadlocks(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		app := &reporter{}
		ctx := scope.With(conn.Context(t.Context()), app)
		attempts := 0
		err := db.TransactionWithAttempts(ctx, 3, func(ctx context.Context) error {
			attempts++
			return db.AfterCommit(ctx, func(context.Context) error {
				return &db.QueryError{SQL: "update dbtest_posts set votes = 1", Err: errors.New("deadlock"), Failure: db.Deadlock}
			})
		})
		if err != nil || attempts != 1 || len(app.reported) != 1 {
			t.Errorf("the transaction ran %d times, returned %v, and reported %v, want 1 run, nil, and the deadlock reported", attempts, err, app.reported)
		}
	})
}

func TestRawQueriesSpreadListsAndRows(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		got, err := db.Select[string](ctx, "select title from dbtest_posts where title in (?) and votes > ? order by id", db.In([]string{"Hello", "Draft", "Missing"}), 10)
		if diff := cmp.Diff([]string{"Hello", "Draft"}, got); err != nil || diff != "" {
			t.Errorf("In read %v (%v), want Hello and Draft", got, err)
		}

		if _, err := db.Select[string](ctx, "select title from dbtest_posts where title in (?)", db.In([]string{})); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Errorf("an empty In returned %v, want an error that says it's empty", err)
		}

		type newUser struct {
			Name  string
			Email string `db:"email_address"`
		}
		users := []newUser{{"Jess", "jess@laravel.com"}, {"James", "james@laravel.com"}}
		result, err := db.Exec(ctx, "insert into dbtest_users (name, email) values ?", db.Rows(users, "name", "email_address"))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 2 {
			t.Errorf("Rows inserted %d (%v), want 2", n, err)
		}
		_, err = db.Exec(ctx, "insert into dbtest_users (email, name) values ?", db.Rows([]db.Values{{"name": "Nuno", "email": "nuno@laravel.com"}}, "email", "name"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err = db.Select[string](ctx, "select name from dbtest_users where email like ? order by id", "%@laravel.com"); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor", "Jess", "James", "Nuno"}, got); diff != "" {
			t.Errorf("names differ (-want +got):\n%s", diff)
		}
		if _, err := db.Exec(ctx, "insert into dbtest_users (name) values ?", db.Rows(users, "nickname")); err == nil || !strings.Contains(err.Error(), "nickname") {
			t.Errorf("Rows with a missing column returned %v, want an error that names it", err)
		}

		count, err := db.SelectOne[int64](ctx, "select count(*) from dbtest_posts where title <> '?' and votes > ?", db.Raw("? * 2", 10))
		if err != nil || count != 2 {
			t.Errorf("a Raw argument counted %d (%v), want 2 posts over 20 votes", count, err)
		}

		titles := db.Table("dbtest_posts").On(conn).WhereRaw("title in (?)", db.In([]string{"Hello", "Popular"})).OrderBy("id")
		built, err := titles.Pluck[string](ctx, "title")
		if err != nil || len(built) != 2 {
			t.Errorf("WhereRaw with In read %v (%v), want Hello and Popular", built, err)
		}
	})
}

func TestSelectSetsScansEachResultSet(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if conn.Dialect() != db.MySQL {
			t.Skip("only MySQL's procedures return several result sets")
		}
		statements := []string{
			"drop procedure if exists dbtest_summary",
			"create procedure dbtest_summary(in minimum int) begin select name from dbtest_users; select title from dbtest_posts where votes > minimum order by id; end",
		}
		for _, statement := range statements {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}

		var names, popular []string
		if err := db.SelectSets(ctx, []any{&names, &popular}, "call dbtest_summary(?)", 50); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Taylor"}, names); diff != "" {
			t.Errorf("the first set differs (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff([]string{"Popular", "Draft"}, popular); diff != "" {
			t.Errorf("the second set differs (-want +got):\n%s", diff)
		}

		var one, two, three []string
		if err := db.SelectSets(ctx, []any{&one, &two, &three}, "select name from dbtest_users"); err == nil {
			t.Error("SelectSets with more slices than sets succeeded, want an error")
		}
	})
}

func TestListenersSeeEachQueryThatRan(t *testing.T) {
	var seen []db.ExecutedQuery
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", Listener: func(ctx context.Context, q db.ExecutedQuery) {
		if ctx.Value(listenerKey{}) != "request" {
			t.Errorf("the listener got a context without the query's values")
		}
		seen = append(seen, q)
	}}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	ctx := conn.Context(context.WithValue(t.Context(), listenerKey{}, "request"))
	if _, err := db.Exec(ctx, "create table listened (id integer)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("listened").Insert(ctx, db.Values{"id": 42}); err != nil {
		t.Fatal(err)
	}
	err = db.Transaction(ctx, func(ctx context.Context) error {
		if err := db.Table("listened").Insert(ctx, db.Values{"id": 43}); err != nil {
			return err
		}

		return db.Transaction(ctx, func(ctx context.Context) error {
			return db.Table("listened").Insert(ctx, db.Values{"id": 44})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "select * from missing"); err == nil {
		t.Fatal("a query on a missing table succeeded")
	}

	var statements []string
	for _, q := range seen {
		statements = append(statements, q.SQL)
		if q.Dialect != db.SQLite || q.Duration <= 0 {
			t.Errorf("the listener saw %+v, want SQLite and a duration", q)
		}
	}
	insert := `insert into "listened" ("id") values (?)`
	want := []string{"create table listened (id integer)", insert, "begin", insert, "savepoint laravel_2", insert, "release savepoint laravel_2", "commit"}
	if diff := cmp.Diff(want, statements); diff != "" {
		t.Errorf("the listener saw other queries (-want +got):\n%s", diff)
	}
}

type listenerKey struct{}

func TestDecimalsKeepEveryDigitInColumnsAndSums(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_orders", func(table *db.Blueprint) {
			table.ID()
			table.Decimal("total", 12, 2)
			table.Decimal("tip", 12, 2).Nullable()
		})
		orders := db.Table("dbtest_orders").On(conn)
		err := orders.Insert(ctx,
			db.Values{"total": numeric.MustParse("0.10"), "tip": nil},
			db.Values{"total": numeric.MustParse("0.20"), "tip": numeric.MustParse("1.05")},
			db.Values{"total": numeric.MustParse("9999999999.99"), "tip": nil},
		)
		if err != nil {
			t.Fatal(err)
		}

		type orderRow struct {
			Total numeric.Decimal
			Tip   *numeric.Decimal
		}
		order, err := orders.Where("total", "=", numeric.MustParse("0.2")).First[orderRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !order.Total.Equal(numeric.MustParse("0.20")) || order.Tip == nil || !order.Tip.Equal(numeric.MustParse("1.05")) {
			t.Errorf("read %s and %v, want 0.20 and 1.05", order.Total, order.Tip)
		}

		if sumsFloats := conn.Dialect() == db.SQLite; sumsFloats {
			return
		}
		var small, all numeric.Decimal
		small, err = orders.Where("total", "<", 1).Sum[numeric.Decimal](ctx, "total")
		if err != nil || !small.Equal(numeric.MustParse("0.3")) {
			t.Errorf("Sum = %s (%v), want exactly 0.3", small, err)
		}
		all, err = orders.Sum[numeric.Decimal](ctx, "total")
		if err != nil || !all.Equal(numeric.MustParse("10000000000.29")) {
			t.Errorf("Sum = %s (%v), want 10000000000.29", all, err)
		}
	})
}

func TestTypesWithTextMethodsBindAndScanAsText(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if err := db.From(ctx).Schema().DropIfExists(ctx, "dbtest_logins"); err != nil {
			t.Fatal(err)
		}
		err := db.From(ctx).Schema().Create(ctx, "dbtest_logins", func(table *db.Blueprint) {
			table.UUID("id")
			table.IPAddress("ip_address")
			table.IPAddress("forwarded_for").Nullable()
		})
		if err != nil {
			t.Fatal(err)
		}

		id := uuid.MustParse("019a6c1e-7b2d-7c3e-8f4a-5b6c7d8e9f01")
		ip := netip.MustParseAddr("203.0.113.7")
		if _, err := db.Exec(ctx, "insert into dbtest_logins (id, ip_address, forwarded_for) values (?, ?, ?)", id, ip, (*netip.Addr)(nil)); err != nil {
			t.Fatal(err)
		}
		if err := db.Table("dbtest_logins").Insert(ctx, db.Values{"id": uuid.Nil(), "ip_address": netip.MustParseAddr("2001:db8::1"), "forwarded_for": &ip}); err != nil {
			t.Fatal(err)
		}

		if stored, err := db.SelectOne[string](ctx, "select ip_address from dbtest_logins where id = ?", id); err != nil || stored != "203.0.113.7" {
			t.Errorf("the address was stored as %q, %v, want its text", stored, err)
		}

		type Login struct {
			ID           uuid.UUID
			IPAddress    netip.Addr
			ForwardedFor *netip.Addr
		}
		logins, err := db.Table("dbtest_logins").OrderBy("id").Get[Login](ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []Login{
			{ID: uuid.Nil(), IPAddress: netip.MustParseAddr("2001:db8::1"), ForwardedFor: &ip},
			{ID: id, IPAddress: ip},
		}
		if diff := cmp.Diff(want, logins, cmp.Comparer(func(a, b netip.Addr) bool { return a == b })); diff != "" {
			t.Errorf("the logins differ (-want +got):\n%s", diff)
		}

		ids, err := db.Select[uuid.UUID](ctx, "select id from dbtest_logins order by id")
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]uuid.UUID{uuid.Nil(), id}, ids); diff != "" {
			t.Errorf("the IDs differ (-want +got):\n%s", diff)
		}

		if address, err := db.SelectOne[netip.Addr](ctx, "select ip_address from dbtest_logins where id = ?", id); err != nil || address != ip {
			t.Errorf("a single address scanned as %v, %v, want %v", address, err, ip)
		}

		if bad, err := db.SelectOne[uuid.UUID](ctx, "select ip_address from dbtest_logins where id = ?", id); err == nil {
			t.Errorf("an address scanned into a UUID as %v, want an error", bad)
		}
	})
}

func TestConcurrentWorkInATransactionTakesTurns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx, cancel := context.WithTimeout(conn.Context(t.Context()), 20*time.Second)
		defer cancel()

		err := db.Transaction(ctx, func(ctx context.Context) error {
			var wg sync.WaitGroup
			errs := make(chan error, 16)
			for i := range 8 {
				wg.Go(func() {
					ctx := db.Concurrent(ctx)
					for range 5 {
						posts, err := db.Table("dbtest_posts").OrderBy("id").Get[Post](ctx)
						if err != nil {
							errs <- err
							return
						}
						if _, err := db.Table("dbtest_posts").Where("id", "=", posts[i%3].ID).Increment(ctx, "votes", 1); err != nil {
							errs <- err
							return
						}
						err = db.Transaction(ctx, func(ctx context.Context) error {
							_, err := db.Table("dbtest_users").InsertGetID(ctx, db.Values{"name": "Nested", "email": str.UUID()})
							if err == nil && i%2 == 0 {
								err = errors.New("roll back")
							}
							return err
						})
						if err != nil && err.Error() != "roll back" {
							errs <- err
							return
						}
					}
				})
			}
			wg.Wait()
			close(errs)

			return <-errs
		})
		if err != nil {
			t.Fatal(err)
		}

		votes, err := db.Table("dbtest_posts").Sum[int64](ctx, "votes")
		if err != nil || votes != 611+40 {
			t.Errorf("the posts have %d votes, %v, want each of the 40 increments", votes, err)
		}
		nested, err := db.Table("dbtest_users").Where("name", "=", "Nested").Count(ctx)
		if err != nil || nested != 20 {
			t.Errorf("%d nested inserts committed, %v, want the 20 whose savepoints were released", nested, err)
		}
	})
}

// TestDatabaseSQLMethodsTakeTurnsInATransaction runs the queries that code
// sqlc generates, with database/sql's methods, at the same time in one
// transaction, so each one's rows must be read before another's query runs.
func TestDatabaseSQLMethodsTakeTurnsInATransaction(t *testing.T) {
	read := func(ctx context.Context) error {
		for range 10 {
			var count int
			if err := db.From(ctx).QueryRowContext(ctx, "select count(*) from dbtest_posts").Scan(&count); err != nil || count != 3 {
				return fmt.Errorf("QueryRowContext counted %d posts, %w", count, err)
			}
			rows, err := db.From(ctx).QueryContext(ctx, "select title from dbtest_posts order by id")
			if err != nil {
				return err
			}
			var titles []string
			for rows.Next() {
				var title string
				if err := rows.Scan(&title); err != nil {
					return err
				}
				titles = append(titles, title)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(titles) != 3 {
				return fmt.Errorf("QueryContext read %q, %w", titles, err)
			}
		}

		return nil
	}

	each(t, func(t *testing.T, conn *db.DB) {
		ctx, cancel := context.WithTimeout(conn.Context(t.Context()), 20*time.Second)
		defer cancel()

		err := db.Transaction(ctx, func(ctx context.Context) error {
			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for range 8 {
				wg.Go(func() { errs <- read(db.Concurrent(ctx)) })
			}
			wg.Wait()
			close(errs)

			var failures []error
			for err := range errs {
				failures = append(failures, err)
			}

			return errors.Join(failures...)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestPreparedStatementsTakeTurnsInATransaction uses one statement that
// PrepareContext prepared in a transaction from several goroutines, beside
// the transaction's other queries, as sqlc's prepared queries do.
func TestPreparedStatementsTakeTurnsInATransaction(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx, cancel := context.WithTimeout(conn.Context(t.Context()), 20*time.Second)
		defer cancel()
		placeholder := "?"
		if conn.Dialect() == db.Postgres {
			placeholder = "$1"
		}

		err := db.Transaction(ctx, func(ctx context.Context) error {
			title, err := db.From(ctx).PrepareContext(ctx, "select title from dbtest_posts where votes >= "+placeholder+" order by id")
			if err != nil {
				return err
			}
			defer title.Close()
			vote, err := db.From(ctx).PrepareContext(ctx, "update dbtest_posts set votes = votes + 1 where id = "+placeholder)
			if err != nil {
				return err
			}
			defer vote.Close()

			read := func(ctx context.Context) error {
				for range 10 {
					var first string
					if err := title.QueryRowContext(ctx, 0).Scan(&first); err != nil || first == "" {
						return fmt.Errorf("QueryRowContext read %q, %w", first, err)
					}
					rows, err := title.QueryContext(ctx, 0)
					if err != nil {
						return err
					}
					var titles []string
					for rows.Next() {
						var title string
						if err := rows.Scan(&title); err != nil {
							return err
						}
						titles = append(titles, title)
					}
					if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(titles) != 3 {
						return fmt.Errorf("QueryContext read %q, %w", titles, err)
					}
					posts, err := db.Table("dbtest_posts").Get[Post](ctx)
					if err != nil {
						return err
					}
					if _, err := vote.ExecContext(ctx, posts[0].ID); err != nil {
						return err
					}
				}

				return nil
			}

			var wg sync.WaitGroup
			errs := make(chan error, 8)
			for range 8 {
				wg.Go(func() { errs <- read(db.Concurrent(ctx)) })
			}
			wg.Wait()
			close(errs)

			var failures []error
			for err := range errs {
				failures = append(failures, err)
			}
			if err := errors.Join(failures...); err != nil {
				return err
			}

			votes, err := db.Table("dbtest_posts").Sum[int64](ctx, "votes")
			if err != nil || votes != 611+80 {
				return fmt.Errorf("the posts have %d votes, %w, want each of the 80 prepared updates", votes, err)
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestWorkThatWouldWaitForItselfInATransactionFails(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx, cancel := context.WithTimeout(conn.Context(t.Context()), 20*time.Second)
		defer cancel()

		err := db.Transaction(ctx, func(outer context.Context) error {
			err := db.Transaction(outer, func(context.Context) error {
				_, err := db.Table("dbtest_posts").Count(outer)
				return err
			})
			if !errors.Is(err, db.ErrSavepointOpen) {
				t.Errorf("a query with the outer ctx inside a nested transaction returned %v, want ErrSavepointOpen", err)
			}

			for _, err := range db.Cursor[Post](outer, "select * from dbtest_posts") {
				if err != nil {
					return err
				}
				if _, err := db.Table("dbtest_posts").Count(outer); !errors.Is(err, db.ErrCursorOpen) {
					t.Errorf("a query inside a cursor loop returned %v, want ErrCursorOpen", err)
				}
				break
			}

			_, err = db.Table("dbtest_posts").Count(outer)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestQueryContextReadsNullColumns reads a NULL column through
// database/sql's QueryContext, outside a transaction and in one.
func TestQueryContextReadsNullColumns(t *testing.T) {
	read := func(ctx context.Context) ([]sql.NullString, error) {
		rows, err := db.From(ctx).QueryContext(ctx, "select body from dbtest_posts order by id")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var bodies []sql.NullString
		for rows.Next() {
			var body sql.NullString
			if err := rows.Scan(&body); err != nil {
				return nil, err
			}
			bodies = append(bodies, body)
		}

		return bodies, rows.Err()
	}

	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		want := []sql.NullString{{}, {}, {}}

		bodies, err := read(ctx)
		if err != nil || !slices.Equal(bodies, want) {
			t.Errorf("QueryContext read %v, %v, want three NULL bodies", bodies, err)
		}
		err = db.Transaction(ctx, func(ctx context.Context) error {
			bodies, err = read(ctx)
			return err
		})
		if err != nil || !slices.Equal(bodies, want) {
			t.Errorf("QueryContext in a transaction read %v, %v, want three NULL bodies", bodies, err)
		}
	})
}

// TestPreparedStatementsInATransactionReachTheListener runs a statement that
// PrepareContext prepared in a transaction, on a connection with a logger and
// a listener, which see each of its queries and statements.
func TestPreparedStatementsInATransactionReachTheListener(t *testing.T) {
	var mu sync.Mutex
	var executed []db.ExecutedQuery
	var logs strings.Builder
	conn, err := db.Open(db.Config{
		URL:    "sqlite::memory:",
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Listener: func(ctx context.Context, q db.ExecutedQuery) {
			mu.Lock()
			defer mu.Unlock()
			if ctx == nil {
				t.Errorf("the listener got a nil context for %q", q.SQL)
			}
			executed = append(executed, q)
		},
	}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := conn.Context(t.Context())

	err = db.Transaction(ctx, func(ctx context.Context) error {
		if _, err := db.From(ctx).ExecContext(ctx, "create table notes (body text)"); err != nil {
			return err
		}
		insert, err := db.From(ctx).PrepareContext(ctx, "insert into notes (body) values (?)")
		if err != nil {
			return err
		}
		defer insert.Close()
		if _, err := insert.ExecContext(ctx, "first"); err != nil {
			return err
		}
		count, err := db.From(ctx).PrepareContext(ctx, "select count(*) from notes")
		if err != nil {
			return err
		}
		defer count.Close()
		var notes int

		return count.QueryRowContext(ctx).Scan(&notes)
	})
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	var statements []string
	for _, q := range executed {
		statements = append(statements, q.SQL)
		if q.Duration < 0 || q.Duration > time.Minute {
			t.Errorf("%q took %v, want the time it ran", q.SQL, q.Duration)
		}
	}
	want := []string{"begin", "create table notes (body text)", "insert into notes (body) values (?)", "select count(*) from notes", "commit"}
	if !slices.Equal(statements, want) {
		t.Errorf("the listener saw %q, want %q", statements, want)
	}
	if !strings.Contains(logs.String(), `sql="insert into notes (body) values (?)"`) {
		t.Errorf("the logger logged %s, want the prepared insert", logs.String())
	}
}

// TestCanceledQueryContextReportsTheCancellation cancels a query's context
// while its rows are being read, which ends them with the cancellation.
func TestCanceledQueryContextReportsTheCancellation(t *testing.T) {
	var mu sync.Mutex
	var executed []string
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", Listener: func(_ context.Context, q db.ExecutedQuery) {
		mu.Lock()
		defer mu.Unlock()
		executed = append(executed, q.SQL)
	}}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithCancel(conn.Context(t.Context()))
	defer cancel()
	query := "with recursive n(i) as (select 1 union all select i + 1 from n where i < 100000) select i from n"

	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("the query returned no rows: %v", rows.Err())
	}
	cancel()
	read := 1
	for rows.Next() {
		read++
	}
	err = rows.Err()
	_ = rows.Close()

	if !errors.Is(err, context.Canceled) {
		t.Errorf("reading %d rows ended with %v, want context.Canceled", read, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(executed, query) {
		t.Errorf("the listener saw the canceled query as a success")
	}
}

// TestQueryContextReportsAFailedResultSet runs two MySQL statements whose
// second fails, so moving to its result set reports the failure.
func TestQueryContextReportsAFailedResultSet(t *testing.T) {
	mysqlURL := os.Getenv("LARAVEL_TEST_MYSQL_URL")
	if mysqlURL == "" {
		t.Skip("LARAVEL_TEST_MYSQL_URL isn't set")
	}
	conn, err := db.Open(db.Config{URL: mysqlURL + "?multiStatements=true"}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := conn.Context(t.Context())

	rows, err := conn.QueryContext(ctx, "select 1; select * from dbtest_missing")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if rows.NextResultSet() {
		t.Error("NextResultSet moved to the failed statement's result set")
	}

	if err := rows.Err(); !strings.Contains(fmt.Sprint(err), "dbtest_missing") {
		t.Errorf("rows.Err() is %v, want the second statement's error", err)
	}
}

// TestPreparedStatementsReachTheListener runs statements that PrepareContext
// prepared outside a transaction, as sqlc's prepared queries do, on a
// connection with a logger and a listener, which see each query and
// statement that succeeds, and none that fails or is canceled.
func TestPreparedStatementsReachTheListener(t *testing.T) {
	for _, u := range databaseURLs(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			var mu sync.Mutex
			var executed []db.ExecutedQuery
			var logs strings.Builder
			conn, err := db.Open(db.Config{
				URL:    u.url,
				Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				Listener: func(ctx context.Context, q db.ExecutedQuery) {
					mu.Lock()
					defer mu.Unlock()
					executed = append(executed, q)
				},
			}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			ctx := conn.Context(t.Context())
			placeholder := "?"
			if conn.Dialect() == db.Postgres {
				placeholder = "$1"
			}
			for _, statement := range []string{
				"drop table if exists dbtest_prepared",
				"create table dbtest_prepared (id integer primary key, body varchar(255))",
				"insert into dbtest_prepared (id, body) values (1, 'first'), (2, null)",
			} {
				if _, err := conn.Exec(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _, _ = conn.Exec(context.Background(), "drop table dbtest_prepared") })
			mu.Lock()
			executed = nil
			mu.Unlock()

			bodies := "select body from dbtest_prepared where id >= " + placeholder + " order by id"
			query, err := conn.PrepareContext(ctx, bodies)
			if err != nil {
				t.Fatal(err)
			}
			defer query.Close()
			rows, err := query.QueryContext(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			var got []sql.NullString
			for rows.Next() {
				var body sql.NullString
				if err := rows.Scan(&body); err != nil {
					t.Fatal(err)
				}
				got = append(got, body)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil || !slices.Equal(got, []sql.NullString{{String: "first", Valid: true}, {}}) {
				t.Errorf("QueryContext read %v, %v, want first and NULL", got, err)
			}
			var body sql.NullString
			if err := query.QueryRowContext(ctx, 2).Scan(&body); err != nil || body.Valid {
				t.Errorf("QueryRowContext read %v, %v, want NULL", body, err)
			}

			update := "update dbtest_prepared set body = 'second' where id = " + placeholder
			exec, err := conn.PrepareContext(ctx, update)
			if err != nil {
				t.Fatal(err)
			}
			defer exec.Close()
			if result, err := exec.ExecContext(ctx, 2); err != nil {
				t.Errorf("ExecContext failed: %v", err)
			} else if affected, _ := result.RowsAffected(); affected != 1 {
				t.Errorf("ExecContext updated %d rows, want 1", affected)
			}

			duplicate := "insert into dbtest_prepared (id, body) values (" + placeholder + ", 'again')"
			failing, err := conn.PrepareContext(ctx, duplicate)
			if err != nil {
				t.Fatal(err)
			}
			defer failing.Close()
			_, err = failing.ExecContext(ctx, 1)
			var queryErr *db.QueryError
			if !errors.As(err, &queryErr) || queryErr.SQL != duplicate {
				t.Errorf("the duplicate insert failed with %v, want a *db.QueryError", err)
			}

			numbers := "with recursive n(i) as (select 1 union all select i + 1 from n where i < 1000) select i from n"
			long, err := conn.PrepareContext(ctx, numbers)
			if err != nil {
				t.Fatal(err)
			}
			defer long.Close()
			canceled, cancel := context.WithCancel(ctx)
			rows, err = long.QueryContext(canceled)
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() {
				t.Fatalf("the long query returned no rows: %v", rows.Err())
			}
			cancel()
			time.Sleep(50 * time.Millisecond)
			for rows.Next() {
			}
			if err := rows.Err(); !errors.Is(err, context.Canceled) {
				t.Errorf("the canceled query's rows ended with %v, want context.Canceled", err)
			}
			_ = rows.Close()

			mu.Lock()
			defer mu.Unlock()
			var statements []string
			for _, q := range executed {
				statements = append(statements, q.SQL)
				if q.Duration <= 0 || q.Duration > time.Minute {
					t.Errorf("%q took %v, want the time it ran", q.SQL, q.Duration)
				}
			}
			if want := []string{bodies, bodies, update}; !slices.Equal(statements, want) {
				t.Errorf("the listener saw %q, want %q", statements, want)
			}
			for _, sql := range []string{bodies, update, duplicate} {
				if !strings.Contains(logs.String(), fmt.Sprintf("sql=%q", sql)) {
					t.Errorf("the logger didn't log %q:\n%s", sql, logs.String())
				}
			}
		})
	}
}

func TestTransactionValueReturnsResultOrRollsBack(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		id, err := db.TransactionValue(ctx, func(ctx context.Context) (int64, error) {
			return db.Table("dbtest_users").InsertGetID(ctx, db.Values{"name": "TxValue", "email": "txvalue@laravel.com"})
		})
		if err != nil || id == 0 {
			t.Fatalf("TransactionValue returned (%d, %v), want non-zero ID and nil error", id, err)
		}
		name, err := db.Table("dbtest_users").WhereEq("id", id).Value[string](ctx, "name")
		if err != nil || name != "TxValue" {
			t.Fatalf("committed row = (%q, %v), want TxValue", name, err)
		}

		boom := errors.New("rollback")
		gotID, err := db.TransactionValue(ctx, func(ctx context.Context) (int64, error) {
			created, err := db.Table("dbtest_users").InsertGetID(ctx, db.Values{"name": "RolledBack", "email": "rolledback@laravel.com"})
			if err != nil {
				return 0, err
			}
			return created, boom
		})
		if !errors.Is(err, boom) || gotID != 0 {
			t.Fatalf("failed TransactionValue returned (%d, %v), want (0, %v)", gotID, err, boom)
		}
		exists, err := db.Table("dbtest_users").WhereEq("email", "rolledback@laravel.com").Exists(ctx)
		if err != nil || exists {
			t.Fatalf("rolled-back row exists = (%v, %v), want (false, nil)", exists, err)
		}

		attemptID, err := db.TransactionValueWithAttempts(ctx, 3, func(ctx context.Context) (int64, error) {
			return db.Table("dbtest_users").InsertGetID(ctx, db.Values{"name": "TxAttempts", "email": "txattempts@laravel.com"})
		})
		if err != nil || attemptID == 0 {
			t.Fatalf("TransactionValueWithAttempts returned (%d, %v), want non-zero ID and nil error", attemptID, err)
		}
	})
}

func TestConnectionInitRunsOnEveryNewConnection(t *testing.T) {
	cases := []struct {
		name  string
		url   string
		init  []string
		query string
		want  string
	}{
		{
			name:  "sqlite",
			url:   "sqlite::memory:",
			init:  []string{"pragma user_version = 42"},
			query: "pragma user_version",
			want:  "42",
		},
		{
			name:  "postgres",
			url:   os.Getenv("LARAVEL_TEST_POSTGRES_URL"),
			init:  []string{"set application_name = 'laravel-init-test'"},
			query: "show application_name",
			want:  "laravel-init-test",
		},
		{
			name:  "mysql",
			url:   os.Getenv("LARAVEL_TEST_MYSQL_URL"),
			init:  []string{"set @laravel_init_test = 'ok'"},
			query: "select @laravel_init_test",
			want:  "ok",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: c.url, Init: c.init}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			got, err := db.SelectOne[string](conn.Context(t.Context()), c.query)
			if err != nil || got != c.want {
				t.Errorf("%s init query = %q, %v; want %q", c.name, got, err, c.want)
			}

			// A failing Init statement fails connection acquisition cleanly.
			bad, err := db.Open(db.Config{URL: c.url, Init: []string{"select * from dbtest_nonexistent_init_table"}}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = bad.Close() })
			if _, err := bad.Exec(t.Context(), "select 1"); err == nil {
				t.Errorf("%s invalid Init succeeded, want an error", c.name)
			}
		})
	}
}

func TestUnpreparedRunsMultipleStatements(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		_ = conn.Schema().DropIfExists(ctx, "dbtest_unprepared")
		t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), "dbtest_unprepared") })

		script := `
			create table dbtest_unprepared (id integer primary key, message varchar(255));
			insert into dbtest_unprepared (id, message) values (1, 'first');
			insert into dbtest_unprepared (id, message) values (2, 'second');
		`
		if _, err := db.Unprepared(ctx, script); err != nil {
			t.Fatalf("Unprepared failed: %v", err)
		}

		messages, err := db.Select[string](ctx, "select message from dbtest_unprepared order by id")
		if err != nil {
			t.Fatalf("Select after Unprepared failed: %v", err)
		}
		if diff := cmp.Diff([]string{"first", "second"}, messages); diff != "" {
			t.Errorf("messages after Unprepared differ (-want +got):\n%s", diff)
		}
	})
}
