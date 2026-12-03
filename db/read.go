package db

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// ToSQL compiles the query into a SELECT statement for ctx's dialect and
// returns the SQL string along with its bound argument values without executing
// the query.
func (q *Query) ToSQL(ctx context.Context) (string, []any, error) {
	conn := q.conn(ctx)
	sql, args, err := q.compileSelect(conn)
	values := make([]any, len(args))
	for i, arg := range args {
		if c, ok := arg.(clock); ok {
			arg = c.value(ctx)
		}
		values[i] = arg
	}

	return conn.rebind(sql), values, err
}

// compileSelect writes the select statement with ? placeholders.
func (q *Query) compileSelect(conn *DB) (string, []any, error) {
	d := conn.dialect
	if q.err != nil {
		return "", nil, q.err
	}
	if len(q.unions) > 0 {
		return q.compileUnion(conn)
	}
	if q.limitPer != "" && (q.limit != nil || q.offset > 0) {
		return q.compileLimitPer(conn)
	}

	sql, args, err := q.compileBody(conn)
	if err != nil {
		return "", nil, err
	}
	order, args, err := orderSQL(conn, q.orders, q.groups, args)

	return sql + order + q.limitSQL(d) + q.lockSQL(d), args, err
}

// compileUnion writes the query and the queries it adds with Union, each
// in parentheses, then the query's order and limit, which apply to every
// row. SQLite refuses a union of parenthesized queries, so it selects from
// each as a subquery.
func (q *Query) compileUnion(conn *DB) (string, []any, error) {
	d := conn.dialect
	if q.lock != "" || q.limitPer != "" {
		return "", nil, errors.New("db: a query with a union can't lock its rows or use LimitPer")
	}
	open := "("
	if d == SQLite {
		open = "select * from ("
	}

	first, args, err := q.compileBody(conn)
	if err != nil {
		return "", nil, err
	}
	sql := open + first + ")"
	for _, u := range q.unions {
		// Each query of the union reads the page's keys, so every row holds them.
		query := u.query
		if q.keys != nil {
			query = query.clone()
			query.keys = q.keys
		}
		member, memberArgs, err := query.compileSelect(conn)
		if err != nil {
			return "", nil, err
		}
		if u.all {
			sql += " union all "
		} else {
			sql += " union "
		}
		sql += open + member + ")"
		args = append(args, memberArgs...)
	}
	order, args, err := orderSQL(conn, unionOrders(q.orders), nil, args)

	return sql + order + q.limitSQL(d), args, err
}

// unionOrders returns orders with each column named without its table,
// since a union's rows have no table to sort by.
func unionOrders(orders []order) []order {
	orders = slices.Clone(orders)
	for i, o := range orders {
		if column := withoutTable(o.column); column != o.column {
			orders[i].sql = sortedBy(column, o.desc)
		}
	}

	return orders
}

// orderSQL returns the order by clause, and args with its values added.
func orderSQL(conn *DB, orders []order, groups []string, args []any) (string, []any, error) {
	exprs, err := compiledOrders(conn, orders, groups)
	if err != nil || len(exprs) == 0 {
		return "", args, err
	}
	sql, orderArgs := joined(exprs)

	return " order by " + sql, append(args, orderArgs...), nil
}

// compiledOrders writes each order. A JSON path that the query groups by
// sorts by the grouped expression, the path's text, since PostgreSQL and
// MySQL refuse to sort a group by its JSON value.
func compiledOrders(conn *DB, orders []order, groups []string) ([]Expr, error) {
	exprs := make([]Expr, len(orders))
	for i, o := range orders {
		sql := o.sql
		if strings.Contains(o.column, "->") && slices.Contains(groups, o.column) {
			sql = func(conn *DB) (Expr, error) {
				column, err := conn.dialect.column(o.column)
				return Expr{SQL: column + directionSQL(o.desc)}, err
			}
		}
		var err error
		if exprs[i], err = sql(conn); err != nil {
			return nil, err
		}
	}

	return exprs, nil
}

// compile writes each fragment for the dialect.
func compile(conn *DB, fragments []fragment) ([]Expr, error) {
	exprs := make([]Expr, len(fragments))
	for i, f := range fragments {
		var err error
		if exprs[i], err = f(conn); err != nil {
			return nil, err
		}
	}

	return exprs, nil
}

// joined returns the SQL of exprs separated by commas, and their args.
func joined(exprs []Expr) (string, []any) {
	sqls := make([]string, len(exprs))
	var args []any
	for i, expr := range exprs {
		sqls[i] = expr.SQL
		args = append(args, expr.Args...)
	}

	return strings.Join(sqls, ", "), args
}

// compileBody writes the select statement up to its having clause.
func (q *Query) compileBody(conn *DB) (string, []any, error) {
	d := conn.dialect
	columns, err := compile(conn, fragments(q.columns))
	if err != nil {
		return "", nil, err
	}
	joins, err := compile(conn, q.joins)
	if err != nil {
		return "", nil, err
	}

	var sb strings.Builder
	sb.WriteString("select ")
	if q.distinct {
		sb.WriteString("distinct ")
	}
	if len(columns) == 0 {
		sb.WriteString("*")
	}
	list, args := joined(columns)
	sb.WriteString(list)
	if q.keys != nil {
		keys, err := q.keys.keySQL(d)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(keys)
	}
	if q.from == nil {
		sb.WriteString(" from " + d.Quote(q.table))
	} else {
		from, err := q.from(conn)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(" from " + from.SQL)
		args = append(args, from.Args...)
	}

	for _, join := range joins {
		sb.WriteString(" " + join.SQL)
		args = append(args, join.Args...)
	}
	if len(q.wheres) > 0 {
		sql, whereArgs, err := conditionSQL(conn, q.wheres)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(" where " + sql)
		args = append(args, whereArgs...)
	}
	for i, column := range q.groups {
		group, err := d.column(column)
		if err != nil {
			return "", nil, err
		}
		if i == 0 {
			sb.WriteString(" group by ")
		} else {
			sb.WriteString(", ")
		}
		sb.WriteString(group)
	}
	if len(q.havings) > 0 {
		sql, havingArgs, err := conditionSQL(conn, q.havings)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(" having " + sql)
		args = append(args, havingArgs...)
	}

	return sb.String(), args, nil
}

// distinctLimitPer reports whether q combines Distinct with an active
// LimitPer (one that has a limit or offset) and no union.
func (q *Query) distinctLimitPer() bool {
	return q.distinct && q.limitPer != "" && (q.limit != nil || q.offset > 0) && len(q.unions) == 0
}

// compileLimitPer numbers each group's rows in the query's order, and keeps
// the rows whose numbers fall in the limit and offset.
func (q *Query) compileLimitPer(conn *DB) (string, []any, error) {
	if q.distinct {
		middle, rowFilter, outer, args, err := q.compileDistinctLimitPer(conn, "")
		if err != nil {
			return "", nil, err
		}

		return "select " + strings.Join(outer, ", ") + " from (" + middle + ") as laravel_table where " + rowFilter + " order by laravel_row", args, nil
	}

	d := conn.dialect
	partition, err := d.column(q.limitPer)
	if err != nil {
		return "", nil, err
	}
	orders, err := compiledOrders(conn, q.orders, q.groups)
	if err != nil {
		return "", nil, err
	}
	columns, err := compile(conn, fragments(q.columns))
	if err != nil {
		return "", nil, err
	}
	over := "partition by " + partition
	order, orderArgs := joined(orders)
	if order != "" {
		over += " order by " + order
	}

	outer := outerNames(columns)
	if len(outer) == 0 {
		outer = []string{"*"}
	} else if q.keys != nil {
		for i := range q.keys.columns {
			outer = append(outer, d.Quote(keyName(i)))
		}
	}

	inner := q.clone()
	inner.limitPer, inner.limit, inner.offset, inner.orders, inner.lock, inner.wait = "", nil, 0, nil, "", ""
	if len(inner.columns) == 0 {
		inner.columns = []selected{named(q.alias() + ".*")}
	}
	inner.columns = append(inner.columns, unnamed(fixed("row_number() over ("+over+") as laravel_row", orderArgs...)))
	sql, args, err := inner.compileSelect(conn)

	return "select " + strings.Join(outer, ", ") + " from (" + sql + ") as laravel_table where " + q.limitPerRows() + " order by laravel_row", args, err
}

// compileDistinctLimitPer deduplicates the query's rows in an inner derived
// table before numbering each partition, so joined duplicates don't consume
// per-group limit slots. When pluck is non-empty, outer projects only that
// resolved column from laravel_table.
func (q *Query) compileDistinctLimitPer(conn *DB, pluck string) (middle, rowFilter string, outer []string, args []any, err error) {
	if q.err != nil {
		return "", "", nil, nil, q.err
	}

	d := conn.dialect
	orig := q.columns
	if len(orig) == 0 {
		orig = []selected{named(q.alias() + ".*")}
	}

	distinct := q.clone()
	distinct.limitPer, distinct.limit, distinct.offset, distinct.orders, distinct.lock, distinct.wait = "", nil, 0, nil, "", ""
	distinct.columns = unique(slices.Clone(orig))

	partition, err := q.distinctColumnSQL(d, "laravel_distinct", orig, distinct.columns, q.limitPer, false)
	if err != nil {
		return "", "", nil, nil, err
	}

	orderParts := make([]string, len(q.orders))
	for i, o := range q.orders {
		if o.column == "" {
			raw, _ := o.sql(conn)
			return "", "", nil, nil, fmt.Errorf("db: Distinct with LimitPer orders by columns only, but the query orders by %s", raw.SQL)
		}
		ordered := !(strings.Contains(o.column, "->") && slices.Contains(q.groups, o.column))
		colSQL, err := q.distinctColumnSQL(d, "laravel_distinct", orig, distinct.columns, o.column, ordered)
		if err != nil {
			return "", "", nil, nil, err
		}
		orderParts[i] = colSQL + directionSQL(o.desc)
	}

	if pluck != "" {
		pluckSQL, err := q.distinctColumnSQL(d, "laravel_table", orig, distinct.columns, pluck, false)
		if err != nil {
			return "", "", nil, nil, err
		}
		outer = []string{pluckSQL}
	} else {
		outer, err = distinctOuter(conn, orig, distinct.columns, q.keys)
		if err != nil {
			return "", "", nil, nil, err
		}
	}

	distinctSQL, distinctArgs, err := distinct.compileBody(conn)
	if err != nil {
		return "", "", nil, nil, err
	}

	over := "partition by " + partition
	if len(orderParts) > 0 {
		over += " order by " + strings.Join(orderParts, ", ")
	}
	middle = "select laravel_distinct.*, row_number() over (" + over + ") as laravel_row from (" + distinctSQL + ") as laravel_distinct"

	return middle, q.limitPerRows(), outer, distinctArgs, nil
}

func (q *Query) limitPerRows() string {
	var rows []string
	if q.offset > 0 {
		rows = append(rows, fmt.Sprintf("laravel_row > %d", q.offset))
	}
	if q.limit != nil {
		rows = append(rows, fmt.Sprintf("laravel_row <= %d", q.offset+*q.limit))
	}

	return strings.Join(rows, " and ")
}

func distinctOuter(conn *DB, orig, distinctCols []selected, keys *pageKeys) ([]string, error) {
	d := conn.dialect
	names := make([]string, 0, len(orig))
	for i, item := range orig {
		if origOut := item.output(); origOut != "" {
			curOut := distinctCols[i].output()
			if curOut != origOut {
				names = append(names, d.quotePart(curOut)+" as "+d.quotePart(origOut))
			} else {
				names = append(names, d.quotePart(curOut))
			}
			continue
		}

		expr, err := distinctCols[i].sql(conn)
		if err != nil {
			return nil, err
		}
		extracted := outerNames([]Expr{expr})
		if len(extracted) == 0 {
			return []string{"*"}, nil
		}
		names = append(names, extracted[0])
	}
	if keys != nil {
		for i := range keys.columns {
			names = append(names, d.Quote(keyName(i)))
		}
	}

	return names, nil
}

// outerNames returns the names of columns in the rows of a subquery that
// selects them, so a read of one column, such as Pluck's, doesn't read
// LimitPer's laravel_row too. It returns nil when a column is a whole table
// or raw SQL, which have no name.
func outerNames(columns []Expr) []string {
	var names []string
	for _, column := range columns {
		name := column.SQL
		if _, alias, ok := cutAlias(name); ok {
			name = alias
		} else if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		if name == "*" || strings.ContainsAny(name, "( ") {
			return nil
		}
		names = append(names, name)
	}

	return names
}

func conditionSQL(conn *DB, conditions []condition) (string, []any, error) {
	var sb strings.Builder
	var args []any
	for i, c := range conditions {
		if i > 0 {
			sb.WriteString(" " + c.boolean + " ")
		}
		expr, err := c.sql(conn)
		if err != nil {
			return "", nil, err
		}
		sb.WriteString(expr.SQL)
		args = append(args, expr.Args...)
	}

	return sb.String(), args, nil
}

func (q *Query) limitSQL(d Dialect) string {
	switch {
	case q.limit != nil && q.offset > 0:
		return fmt.Sprintf(" limit %d offset %d", *q.limit, q.offset)
	case q.limit != nil:
		return fmt.Sprintf(" limit %d", *q.limit)
	case q.offset > 0 && d == SQLite:
		return fmt.Sprintf(" limit -1 offset %d", q.offset)
	case q.offset > 0 && (d == MySQL || d == MariaDB):
		return fmt.Sprintf(" limit 18446744073709551615 offset %d", q.offset)
	case q.offset > 0:
		return fmt.Sprintf(" offset %d", q.offset)
	}

	return ""
}

func (q *Query) lockSQL(d Dialect) string {
	lock := " for share"
	switch {
	case q.lock == "" || d == SQLite:
		return ""
	case q.lock == "update":
		lock = " for update"
	case d == MariaDB:
		lock = " lock in share mode"
	}
	if q.wait != "" {
		lock += " " + q.wait
	}

	return lock
}

// source returns where the query's rows come from. A query reads every
// column when it names none, or only whole tables, as in posts.*.
func (q *Query) source(conn *DB) source {
	columns, _ := compile(conn, fragments(q.columns))
	every := !slices.ContainsFunc(columns, func(column Expr) bool {
		return column.SQL != "*" && !strings.HasSuffix(column.SQL, ".*")
	})

	return source{table: q.table, everyColumn: every, keys: q.keys}
}

// query runs the query on conn, holding a transaction's level as kind, and
// returns its rows and where they come from.
func (q *Query) query(ctx context.Context, kind holdKind) (*rows, source, error) {
	conn := q.conn(ctx)
	sql, args, err := q.compileSelect(conn)
	if err != nil {
		return nil, source{}, err
	}
	rows, err := conn.rows(ctx, kind, conn.rebind(sql), args...)

	return rows, q.source(conn), err
}

// Get executes the query and returns every matching row scanned as T:
//
//	users, err := db.Table("users").WhereGt("votes", 100).OrderBy("name").Get[User](ctx)
func (q *Query) Get[T any](ctx context.Context) ([]T, error) {
	rows := []T{}
	err := q.GetInto(ctx, &rows)

	return rows, err
}

// GetInto executes the query and scans every matching row into dst, which must
// be a pointer to a slice of structs or scalar values. GetInto panics if dst
// is not a pointer to a slice.
func (q *Query) GetInto(ctx context.Context, dst any) error {
	rows, source, err := q.query(ctx, statementHold)
	if err != nil {
		return err
	}

	return scanAll(rows, dst, source)
}

// First executes the query with a limit of 1 and returns the first matching
// row scanned as T. If no row matches, First returns a [*NotFoundError], which
// maps to HTTP 404:
//
//	user, err := db.Table("users").WhereEq("email", email).First[User](ctx)
func (q *Query) First[T any](ctx context.Context) (T, error) {
	var value T
	err := q.FirstInto(ctx, &value)

	return value, err
}

// FirstInto executes the query with a limit of 1 and scans the first matching
// row into dst, which must be a pointer to a struct or scalar value. If no row
// matches, FirstInto returns a [*NotFoundError], which maps to HTTP 404.
func (q *Query) FirstInto(ctx context.Context, dst any) error {
	rows, source, err := q.Limit(1).query(ctx, statementHold)
	if err != nil {
		return err
	}

	return scanOne(rows, dst, source)
}

// Find looks up the row whose id column equals id and returns it scanned as T.
// If no row matches, Find returns a [*NotFoundError]:
//
//	user, err := db.Table("users").Find[User](ctx, 42)
func (q *Query) Find[T any](ctx context.Context, id any) (T, error) {
	var value T
	err := q.FindInto(ctx, &value, id)

	return value, err
}

// FindInto looks up the row whose id column equals id and scans it into dst.
// If no row matches, FindInto returns a [*NotFoundError].
func (q *Query) FindInto(ctx context.Context, dst any, id any) error {
	return q.grouped().Where(q.qualify("id"), "=", id).FirstInto(ctx, dst)
}

// grouped returns q with its conditions in parentheses, so a condition
// added after them applies to every row they match, even when they use or.
func (q *Query) grouped() *Query {
	if len(q.wheres) == 0 {
		return q
	}
	c := q.clone()
	c.wheres = []condition{{"and", parenthesized(q.wheres)}}

	return c
}

// qualify prefixes a column with the table, or its alias, when the query
// joins other tables and the column doesn't name a table of its own.
func (q *Query) qualify(column string) string {
	if len(q.joins) == 0 || strings.Contains(column, ".") {
		return column
	}

	return q.alias() + "." + column
}

// Sole returns the sole matching row scanned as T. It returns a
// [*NotFoundError] when no rows match and a [*MultipleRowsError] when more
// than one row matches:
//
//	user, err := db.Table("users").WhereEq("email", email).Sole[User](ctx)
func (q *Query) Sole[T any](ctx context.Context) (T, error) {
	var value T
	err := q.SoleInto(ctx, &value)

	return value, err
}

// SoleInto scans the sole matching row into dst, which must be a pointer. It
// returns a [*NotFoundError] when no rows match, a [*MultipleRowsError] when
// more than one row matches, and panics if dst is not a pointer.
func (q *Query) SoleInto(ctx context.Context, dst any) error {
	target := reflect.ValueOf(dst)
	if target.Kind() != reflect.Pointer {
		panic(fmt.Sprintf("db: Sole needs a pointer, but it was given %T", dst))
	}

	rows := reflect.New(reflect.SliceOf(target.Elem().Type()))
	if err := q.Limit(2).GetInto(ctx, rows.Interface()); err != nil {
		return err
	}
	switch rows.Elem().Len() {
	case 0:
		return &NotFoundError{Table: q.table}
	case 1:
		target.Elem().Set(rows.Elem().Index(0))
		return nil
	}

	return &MultipleRowsError{Table: q.table}
}

// Value fetches a single column from the first matching row and returns it as
// V. If no row matches, Value returns a [*NotFoundError]. Use a pointer type
// such as *string when the column may be NULL:
//
//	email, err := db.Table("users").Where("name", "=", "Taylor").Value[string](ctx, "email")
func (q *Query) Value[V any](ctx context.Context, column string) (V, error) {
	if q.distinctLimitPer() {
		var value V
		rows, err := q.distinctLimitPerRows(ctx, column, true)
		if err != nil {
			return value, err
		}

		return value, scanOne(rows, &value, source{table: q.table})
	}
	if q.distinct && q.limitPer != "" && len(q.unions) == 0 {
		c := q.clone()
		c.limitPer = ""
		return c.only(column).First[V](ctx)
	}

	return q.only(column).First[V](ctx)
}

// Pluck fetches a single column from every matching row and returns the values
// as a slice of V:
//
//	titles, err := db.Table("posts").OrderBy("title").Pluck[string](ctx, "title")
func (q *Query) Pluck[V any](ctx context.Context, column string) ([]V, error) {
	if q.distinctLimitPer() {
		values := []V{}
		rows, err := q.distinctLimitPerRows(ctx, column, false)
		if err != nil {
			return values, err
		}

		return values, scanAll(rows, &values, source{table: q.table})
	}

	return q.only(column).Get[V](ctx)
}

func (q *Query) distinctLimitPerRows(ctx context.Context, column string, one bool) (*rows, error) {
	conn := q.conn(ctx)
	middle, rowFilter, outer, args, err := q.compileDistinctLimitPer(conn, column)
	if err != nil {
		return nil, err
	}
	sql := "select " + strings.Join(outer, ", ") + " from (" + middle + ") as laravel_table where " + rowFilter + " order by laravel_row"
	if one {
		sql += " limit 1"
	}

	return conn.rows(ctx, statementHold, conn.rebind(sql), args...)
}

// only returns the query that reads column of q's rows. Each query of a
// union reads the columns it selects, so a union's column is read from
// its rows, which name it without a table, and the union's order and
// limit move outside them. The union's rows name each column once, and
// the pluck reads the one that the first query selects for column.
func (q *Query) only(column string) *Query {
	if len(q.unions) == 0 {
		return q.Reselect(column)
	}

	inner := q.clone()
	inner.orders, inner.limit, inner.offset = nil, nil, 0
	inner.columns = unique(inner.columns)
	wildcard := slices.ContainsFunc(inner.columns, selected.wildcard)
	name := func(column string) string {
		i := inner.unionIndex(column)
		if i < 0 {
			return withoutTable(column)
		}
		if inner.columns[i].output() == "" || wildcard {
			inner.columns[i] = inner.columns[i].as("laravel_value_" + strconv.Itoa(i))
		}
		return inner.columns[i].output()
	}

	outer := TableSub(inner, "laravel_union").Select(name(column))
	outer.db = q.db
	for _, o := range q.orders {
		if o.column == "" {
			outer = outer.order(o)
		} else {
			outer = outer.orderBy(name(o.column), o.desc)
		}
	}
	outer.limit, outer.offset = q.limit, q.offset

	return outer
}

// Exists reports whether at least one row matches the query.
func (q *Query) Exists(ctx context.Context) (bool, error) {
	conn := q.conn(ctx)
	var sql string
	var args []any
	var err error
	switch {
	case len(q.unions) > 0:
		sql, args, err = q.compileSelect(conn)
		sql = "select 1 from (" + sql + ") as laravel_union limit 1"
	case q.distinctLimitPer():
		var middle, rowFilter string
		middle, rowFilter, _, args, err = q.compileDistinctLimitPer(conn, "")
		sql = "select 1 from (" + middle + ") as laravel_table where " + rowFilter + " limit 1"
	default:
		c := q.clone()
		if c.limit == nil && c.offset == 0 {
			c.limitPer = ""
		}
		c.columns, c.orders, c.keys = []selected{unnamed(fixed("1"))}, nil, nil
		sql, args, err = c.Limit(1).compileSelect(conn)
	}
	if err != nil {
		return false, err
	}

	rows, err := conn.rows(ctx, statementHold, conn.rebind(sql), args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	exists := rows.Next()

	return exists, rows.Err()
}

// Count returns the number of matching rows. When the query uses
// [Query.GroupBy], [Query.Distinct], [Query.Limit], or [Query.Union], Count
// returns the number of rows the query itself would produce (such as the number
// of groups).
func (q *Query) Count(ctx context.Context) (int, error) {
	return aggregated[int](ctx, q, "count(*)", "")
}

// CountDistinct returns the number of distinct non-null values in column across
// matching rows:
//
//	buyers, err := db.Table("orders").CountDistinct(ctx, "user_id")
func (q *Query) CountDistinct(ctx context.Context, column string) (int, error) {
	return aggregated[int](ctx, q, "count(distinct %s)", column)
}

// Sum returns the sum of column across matching rows as V, or 0 when no rows
// match:
//
//	votes, err := db.Table("posts").Where("user_id", "=", 42).Sum[int64](ctx, "votes")
//
// Scan decimal columns into a [numeric.Decimal] to preserve exact precision.
func (q *Query) Sum[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "coalesce(sum(%s), 0)", column)
}

// Avg returns the average of column across matching rows as V. Because an empty
// result averages to SQL NULL, use a pointer type such as *float64 when no rows
// may match.
func (q *Query) Avg[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "avg(%s)", column)
}

// Min returns the minimum value of column across matching rows as V. Use a
// pointer type when no rows may match so SQL NULL scans as nil.
func (q *Query) Min[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "min(%s)", column)
}

// Max returns the maximum value of column across matching rows as V. Use a
// pointer type when no rows may match so SQL NULL scans as nil:
//
//	highest, err := db.Table("posts").Max[*int64](ctx, "votes")
func (q *Query) Max[V any](ctx context.Context, column string) (V, error) {
	return aggregated[V](ctx, q, "max(%s)", column)
}

func aggregated[V any](ctx context.Context, q *Query, format, column string) (V, error) {
	var value V
	err := q.aggregate(ctx, format, column, &value)

	return value, err
}

// aggregate runs the function that format writes, with column in place of
// its %s, over the matching rows. A query that groups, reads distinct rows,
// filters groups with having, limits them, has a union, or locks rows on a
// database with row locks is aggregated as a subquery.
func (q *Query) aggregate(ctx context.Context, format, column string, dst any) error {
	conn := q.conn(ctx)
	c := q.clone()
	c.orders, c.keys = nil, nil

	derived := len(q.groups) > 0 || len(q.havings) > 0 || q.distinct || q.limit != nil || q.offset > 0 || len(q.unions) > 0
	lockSubquery := !derived && q.lock != "" && conn.dialect != SQLite

	var sql string
	var args []any
	var err error
	switch {
	case derived:
		c.orders = q.orders
		var outer string
		if outer, err = c.derivedAggregate(ctx, conn, format, column); err != nil {
			return err
		}
		inner, innerArgs, innerErr := c.compileSelect(conn)
		sql, args, err = "select "+outer+" from ("+inner+") as laravel_aggregate", innerArgs, innerErr
	case lockSubquery:
		outer := format
		if column == "" {
			c.columns = []selected{unnamed(fixed("1"))}
		} else {
			columnSQL, err := conn.dialect.column(column)
			if err != nil {
				return err
			}
			value := conn.dialect.Quote("laravel_value")
			c.columns = []selected{unnamed(fixed(columnSQL + " as " + value))}
			outer = fmt.Sprintf(format, value)
		}
		inner, innerArgs, innerErr := c.compileSelect(conn)
		sql, args, err = "select "+outer+" from ("+inner+") as laravel_aggregate", innerArgs, innerErr
	default:
		fn := format
		if column != "" {
			columnSQL, err := conn.dialect.column(column)
			if err != nil {
				return err
			}
			fn = fmt.Sprintf(format, columnSQL)
		}
		c.columns = []selected{unnamed(fixed(fn))}
		sql, args, err = c.compileSelect(conn)
	}
	if err != nil {
		return err
	}

	rows, err := conn.rows(ctx, statementHold, conn.rebind(sql), args...)
	if err != nil {
		return err
	}

	return scanOne(rows, dst, source{table: q.table})
}

// derivedAggregate sets the columns of c, a query whose rows an aggregate
// reads as a derived table, and returns the aggregate of column over them.
// The derived table names each column once, and the aggregate reads the
// column that the query selects for column: posts.id, not users.id. A
// column the query doesn't select is added when that keeps the rows the
// aggregate reads the same.
func (c *Query) derivedAggregate(ctx context.Context, conn *DB, format, column string) (string, error) {
	d := conn.dialect
	if column == "" && len(c.columns) == 0 && len(c.havings) == 0 && !c.distinct && len(c.unions) == 0 {
		// A row or group counts once whatever it reads, and reading
		// every column fails on a grouped query.
		c.columns = []selected{unnamed(fixed("1"))}
		return format, nil
	}

	if c.distinctLimitPer() && len(c.columns) == 0 {
		c.columns = []selected{named(c.alias() + ".*")}
	}

	covered := c.covers(column)
	if err := c.expandWildcards(ctx, conn); err != nil {
		return "", err
	}
	wildcard := len(c.columns) == 0 || slices.ContainsFunc(c.columns, selected.wildcard)
	c.columns = unique(c.columns)
	if column == "" {
		return format, nil
	}

	byName := func(name string) (string, error) {
		sql, err := d.column(name)
		return fmt.Sprintf(format, sql), err
	}
	i, added := c.unionIndex(column), false
	// Max, min, and a count of distinct values are the same however many
	// times a value repeats.
	repeatable := strings.HasPrefix(format, "max(") || strings.HasPrefix(format, "min(") || strings.HasPrefix(format, "count(distinct")
	unqualified := qualifier(column) == ""
	switch {
	case i >= 0:
	case c.unnamedItems():
		// The column may be an alias of raw SQL, such as "sum(votes) as
		// votes", which the rows name without a table.
		return byName(withoutTable(column))
	case len(c.unions) > 0 && (covered || unqualified):
		// Each query of the union reads the same columns, which the
		// union's rows name without a table.
		return byName(withoutTable(column))
	case len(c.unions) > 0:
		return "", fmt.Errorf("db: the aggregate reads %s from the rows of a union, but the union doesn't select it: select it in each query", column)
	case covered || !c.distinct && len(c.groups) == 0 || slices.Contains(c.groups, column) ||
		c.distinct && repeatable && len(c.groups) == 0 && c.limit == nil && c.offset == 0:
		if len(c.columns) == 0 && c.distinct {
			// Distinct rows stay rows of every column. MySQL refuses * beside
			// another column, so it reads the table's columns by name.
			c.columns = []selected{named("*")}
			if d == MySQL || d == MariaDB {
				c.columns = []selected{named(c.alias() + ".*")}
			}
		}
		c.columns = append(c.columns, named(column))
		i, added = len(c.columns)-1, true
	case unqualified:
		return byName(column)
	default:
		return "", fmt.Errorf("db: the aggregate reads %s from the query's distinct or grouped rows, but the query doesn't select it: select it", column)
	}

	// A column added to the select list, or one beside a whole table, may
	// share its name with another column, and a JSON path has none.
	if added || wildcard || c.columns[i].output() == "" {
		c.columns[i] = c.columns[i].as("laravel_value")
	}

	return byName(c.columns[i].output())
}

// withoutTable returns column without its table, as votes for posts.votes,
// keeping a JSON path, as in options->language.
func withoutTable(column string) string {
	name, path := column, ""
	if i := strings.Index(column, "->"); i >= 0 {
		name, path = column[:i], column[i:]
	}

	return name[strings.LastIndex(name, ".")+1:] + path
}

// ChunkByID iterates over matching rows in slices of at most size, ordered by
// ascending key. Because each page filters past the previous page's last key,
// the loop body can safely update or delete rows without skipping records:
//
//	inactive := db.Table("users").Where("active", "=", false)
//	for users, err := range inactive.ChunkByID[User](ctx, 100, "id") {
//		if err != nil {
//			return err
//		}
//		// ...
//	}
//
// Each page reads key alongside the query's columns, so T needs no field for
// it, and a joined table's column of the same name can't stand in for it. On
// joined queries, an unqualified key resolves against the base table; qualify
// it (such as "posts.id") to key on another table. ChunkByID replaces any existing
// ORDER BY clauses while respecting the query's overall limit and offset.
// Breaking out of the loop stops fetching further pages.
func (q *Query) ChunkByID[T any](ctx context.Context, size int, key string) iter.Seq2[[]T, error] {
	return q.ChunkByIDFunc(ctx, size, key, getRows[T])
}

// ChunkByIDFunc iterates in key-ordered pages like [Query.ChunkByID], calling
// get to load each page's rows. get reads the page with [Query.Get], which
// records each row's key, and may return fewer rows than Get read.
func (q *Query) ChunkByIDFunc[T any](ctx context.Context, size int, key string, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, false, get)
}

// ChunkByIDDesc iterates over matching rows in slices of at most size in
// descending key order, otherwise behaving like [Query.ChunkByID].
func (q *Query) ChunkByIDDesc[T any](ctx context.Context, size int, key string) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, true, getRows[T])
}

// ChunkByIDDescFunc iterates in descending key-ordered pages like
// [Query.ChunkByIDDesc], calling get to load each page's rows.
func (q *Query) ChunkByIDDescFunc[T any](ctx context.Context, size int, key string, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return q.chunkByID(ctx, size, key, true, get)
}

func (q *Query) chunkByID[T any](ctx context.Context, size int, key string, desc bool, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		base := q.grouped()
		column := q.qualify(key)
		after := ">"
		if desc {
			after = "<"
		}
		types := keyTypes(q, reflect.TypeFor[T](), []string{column})
		var last any
		for n := range pageSizes(size, q.limit) {
			page := base.clone()
			page.orders = nil
			page = page.Limit(n).orderBy(column, desc)
			if last != nil {
				// The key condition already skips the rows before this page.
				page = page.Offset(0).Where(column, after, last)
			}
			keys := &pageKeys{columns: []string{column}, types: types}
			page.keys = keys

			rows, err := get(ctx, page)
			if err != nil {
				yield(nil, err)
				return
			}
			read := len(keys.rows)
			if read == 0 && len(rows) > 0 {
				_, err = rowKeys("ChunkByID", keys, rows)
				yield(nil, err)
				return
			}
			if read == 0 {
				return
			}
			// The next page starts after the last row the database returned,
			// whichever of them get returns.
			if last = keys.rows[read-1][0]; last == nil {
				yield(nil, fmt.Errorf("db: ChunkByID pages by %s, but a row holds NULL in it: page by a column that can't be NULL", key))
				return
			}
			if len(rows) > 0 && !yield(rows, nil) || read < n {
				return
			}
		}
	}
}

// pageSizes yields the size of each page, at most size, until the pages
// hold limit rows, when the query has a limit.
func pageSizes(size int, limit *int) iter.Seq[int] {
	return func(yield func(int) bool) {
		remaining := math.MaxInt
		if limit != nil {
			remaining = *limit
		}
		for n := min(size, remaining); n > 0 && yield(n); n = min(size, remaining) {
			remaining -= n
		}
	}
}

// LazyByID fetches rows in pages of size like [Query.ChunkByID] and yields
// each row individually.
func (q *Query) LazyByID[T any](ctx context.Context, size int, key string) iter.Seq2[T, error] {
	return rowByRow(q.ChunkByID[T](ctx, size, key))
}

// LazyByIDDesc fetches rows in descending pages of size like
// [Query.ChunkByIDDesc] and yields each row individually.
func (q *Query) LazyByIDDesc[T any](ctx context.Context, size int, key string) iter.Seq2[T, error] {
	return rowByRow(q.ChunkByIDDesc[T](ctx, size, key))
}

// rowByRow yields each row of each page.
func rowByRow[T any](pages iter.Seq2[[]T, error]) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for rows, err := range pages {
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, row := range rows {
				if !yield(row, nil) {
					return
				}
			}
		}
	}
}

// Chunk iterates over matching rows in slices of at most size using LIMIT and
// OFFSET in the query's existing order:
//
//	for emails, err := range db.Table("users").Select("email").OrderBy("id").Chunk[string](ctx, 100) {
//		// ...
//	}
//
// Chunk yields an error if the query has no ORDER BY clause or if size is less
// than 1. If the loop body modifies columns that affect which rows match, use
// [Query.ChunkByID] instead so rows are not skipped. The query's own limit and
// offset still apply.
func (q *Query) Chunk[T any](ctx context.Context, size int) iter.Seq2[[]T, error] {
	return q.ChunkFunc(ctx, size, getRows[T])
}

// ChunkFunc iterates in offset-based pages like [Query.Chunk], calling get to
// load each page's rows.
func (q *Query) ChunkFunc[T any](ctx context.Context, size int, get func(context.Context, *Query) ([]T, error)) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		switch {
		case len(q.orders) == 0:
			yield(nil, errors.New("db: Chunk needs an order, so the pages don't overlap: add OrderBy, or use ChunkByID"))
			return
		case size < 1:
			yield(nil, fmt.Errorf("db: Chunk needs a size of at least 1, but it was given %d", size))
			return
		}

		offset := q.offset
		for n := range pageSizes(size, q.limit) {
			rows, err := get(ctx, q.Offset(offset).Limit(n))
			if err != nil {
				yield(nil, err)
				return
			}
			if len(rows) > 0 && !yield(rows, nil) || len(rows) < n {
				return
			}
			offset += n
		}
	}
}

// Cursor executes the query once and streams matching rows one at a time
// scanned into T without loading the entire result set into memory:
//
//	for email, err := range db.Table("subscribers").Select("email").Cursor[string](ctx) {
//		if err != nil {
//			return err
//		}
//		// Send the newsletter...
//	}
//
// Cursor holds a database connection open until iteration ends, so keep slow
// work out of the loop. Inside a transaction, running another query while
// iterating fails with [ErrCursorOpen] because the cursor holds the
// transaction's connection.
func (q *Query) Cursor[T any](ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		rows, source, err := q.query(ctx, cursorHold)
		yieldRows(rows, source, err, yield)
	}
}

// yieldRows scans each of rows into a T and yields it, until yield returns
// false. It yields err alone when the query failed.
func yieldRows[T any](rows *rows, source source, err error, yield func(T, error) bool) {
	var zero T
	if err != nil {
		yield(zero, err)
		return
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		yield(zero, err)
		return
	}
	fields, err := columnFields(reflect.TypeFor[T](), columns, source)
	if err != nil {
		yield(zero, err)
		return
	}
	for rows.Next() {
		var row T
		if err := scanRow(rows, fields, reflect.ValueOf(&row), nil); err != nil {
			yield(zero, err)
			return
		}
		if !yield(row, nil) {
			return
		}
	}
	if err := rows.Err(); err != nil {
		yield(zero, err)
	}
}
