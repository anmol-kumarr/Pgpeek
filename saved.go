package main

// Saved connections, and what to do when a database refuses the login.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type saved struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// A name can never be mistaken for a URL or a file such as shop.db.
var savedName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$`)

func checkName(name string) error {
	if !savedName.MatchString(name) {
		return errors.New("a name can have up to 40 letters, digits, - and _")
	}
	if name == "list" {
		return errors.New(`"list" shows the saved databases; choose another name`)
	}
	return nil
}

func savedPath() (string, error) {
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "pgpeek", "connections.json"), err
}

func loadSaved() ([]saved, error) {
	path, err := savedPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []saved
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s is damaged; fix or delete it: %w", path, err)
	}
	return list, nil
}

// storeSaved replaces the file in one step. It holds passwords, so only this
// user may read it.
func storeSaved(list []saved) error {
	path, err := savedPath()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "connections-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func findSaved(list []saved, name string) (saved, bool) {
	i := slices.IndexFunc(list, func(s saved) bool { return s.Name == name })
	if i < 0 {
		return saved{}, false
	}
	return list[i], true
}

// putSaved adds a connection, or replaces the one with the same name.
func putSaved(s saved) error {
	list, err := loadSaved()
	if err != nil {
		return err
	}
	if path, ok := sqlitePath(s.URL); ok { // must work from any folder
		if path, err = filepath.Abs(path); err != nil {
			return err
		}
		s.URL = "sqlite:" + path
	}
	list = slices.DeleteFunc(list, func(old saved) bool { return old.Name == s.Name })
	list = append(list, s)
	slices.SortFunc(list, func(a, b saved) int { return cmp.Compare(a.Name, b.Name) })
	return storeSaved(list)
}

func removeSaved(name string) error {
	list, err := loadSaved()
	if err != nil {
		return err
	}
	if _, ok := findSaved(list, name); !ok {
		return noSaved(name)
	}
	return storeSaved(slices.DeleteFunc(list, func(s saved) bool { return s.Name == name }))
}

func noSaved(name string) error {
	return fmt.Errorf("no saved database is called %q. To see them all: pgpeek list", name)
}

// describe is the text next to a name in the list. It never shows a password.
func (s saved) describe() string {
	kind, _, found := strings.Cut(s.URL, "://")
	if _, ok := sqlitePath(s.URL); ok {
		kind = "sqlite"
	} else if !found {
		kind = "postgresql"
	}
	text := kind + "  " + redact(s.URL)
	if s.ReadOnly {
		text += "  (read-only)"
	}
	return text
}

// ---------- refused logins ----------

// isAuthError says whether another user or password could solve the problem.
func isAuthError(err error) bool {
	var (
		pg *pgconn.PgError
		my *mysql.MySQLError
		mo mongo.CommandError
	)
	switch {
	case err == nil:
		return false
	case errors.As(err, &pg):
		if strings.Contains(pg.Message, "pg_hba.conf") { // this computer is not allowed in
			return false
		}
		return strings.HasPrefix(pg.Code, "28") || strings.Contains(pg.Message, "password authentication failed")
	case errors.As(err, &my):
		return my.Number == 1045 || my.Number == 1698
	case redis.IsAuthError(err):
		return true
	case errors.As(err, &mo) && mo.Code == 18:
		return true
	}
	// These drivers, and old Redis servers, only give a text.
	text := strings.ToLower(err.Error())
	for _, part := range []string{
		"invalid password", "without any password configured", // Redis
		"authentication failed", "bad auth", "requires authentication", // MongoDB
		"provided username", "username and/or password", "authentication required", // Cassandra
	} {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

// splitLogin cuts a URL into the parts before, inside and after user:password@.
func splitLogin(url string) (scheme, login, rest string) {
	scheme, rest, _ = strings.Cut(url, "://")
	end := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		end = i
	}
	if at := strings.LastIndex(rest[:end], "@"); at >= 0 {
		login, rest = rest[:at], rest[at+1:]
	}
	return scheme + "://", login, rest
}

func loginUser(url string) string {
	if !strings.Contains(url, "://") {
		return ""
	}
	_, login, _ := splitLogin(url)
	user, _, _ := strings.Cut(login, ":")
	if plain, err := neturl.PathUnescape(user); err == nil {
		return plain
	}
	return ""
}

// withLogin returns the URL with another user and password.
func withLogin(url, user, password string) string {
	if !strings.Contains(url, "://") { // host=... dbname=...: the last value counts
		quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace
		if user != "" {
			url += " user='" + quote(user) + "'"
		}
		return url + " password='" + quote(password) + "'"
	}
	scheme, old, rest := splitLogin(url)
	switch {
	case strings.HasPrefix(scheme, "postgres"): // settings after ? would win over the new login
		if base, query, ok := strings.Cut(rest, "?"); ok {
			keep := slices.DeleteFunc(strings.Split(query, "&"), func(p string) bool {
				return user != "" && strings.HasPrefix(p, "user=") || strings.HasPrefix(p, "password=")
			})
			if rest = base; len(keep) > 0 {
				rest += "?" + strings.Join(keep, "&")
			}
		}
	case scheme == "mongodb://" && old == "" && user != "" && !strings.Contains(rest, "authSource="):
		// Users are normally kept in the admin database, as the questions assume too.
		switch {
		case strings.Contains(rest, "?"):
			rest += "&"
		case strings.Contains(rest, "/"):
			rest += "?"
		default:
			rest += "/?"
		}
		rest += "authSource=admin"
	}
	switch {
	case password != "":
		return scheme + neturl.UserPassword(user, password).String() + "@" + rest
	case user != "":
		return scheme + neturl.User(user).String() + "@" + rest
	}
	return scheme + rest
}
