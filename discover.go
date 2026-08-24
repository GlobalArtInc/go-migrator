package sqlmig

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

// Migration is one file pair, named the way the ledger has always named it: the
// slug written as a class, with its timestamp behind.
type Migration struct {
	Stamp int64
	Name  string
	Up    string
	Down  string
}

// directive is what a file opens with when it has to run outside a transaction.
const directive = "migrator:no-transaction"

// Transactional reports whether the file may be wrapped. CREATE INDEX
// CONCURRENTLY and its like refuse to be, and an index built without the lock is
// the whole reason to reach for them on a table worth the trouble.
func (m Migration) Transactional() bool {
	for _, line := range strings.Split(m.Up, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "--") {
			return true
		}
		if strings.TrimSpace(strings.TrimPrefix(line, "--")) == directive {
			return false
		}
	}

	return true
}

func (m Migration) Checksum() string {
	sum := sha256.Sum256([]byte(m.Up))

	return hex.EncodeToString(sum[:])
}

// Reversible reports whether the pair has a down to go with the up.
func (m Migration) Reversible() bool {
	return m.Down != ""
}

// all reads the directory the binary carries or the one it was pointed at.
// where is that directory as a person would name it, which is not always root.
// Files that are not .up.sql are passed over, so a README next to the migrations
// is no trouble. A .down.sql with nothing in front of it is: it means the pair
// was split.
func all(files fs.FS, root, where string) ([]Migration, error) {
	entries, err := fs.ReadDir(files, root)
	if err != nil {
		return nil, fmt.Errorf("there is no migrations directory at %s", where)
	}

	found := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			if strings.HasSuffix(name, ".down.sql") {
				up := strings.TrimSuffix(name, ".down.sql") + ".up.sql"
				if _, err := fs.Stat(files, path.Join(root, up)); err != nil {
					return nil, fmt.Errorf("%s is not named <timestamp>-<slug>.up.sql", up)
				}
			}

			continue
		}

		stem := strings.TrimSuffix(name, ".up.sql")
		mark, slug, ok := strings.Cut(stem, "-")
		if !ok {
			return nil, fmt.Errorf("%s is not named <timestamp>-<slug>.up.sql", name)
		}
		stamp, err := strconv.ParseInt(mark, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s is not stamped with a number", name)
		}

		up, err := fs.ReadFile(files, path.Join(root, name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		down, _ := fs.ReadFile(files, path.Join(root, stem+".down.sql"))

		found = append(found, Migration{
			Stamp: stamp,
			Name:  fmt.Sprintf("%s%d", classOf(slug), stamp),
			Up:    string(up),
			Down:  string(down),
		})
	}

	// typeorm ordered by the stamp alone and let the directory listing settle
	// the ties, which happened to be by name; two files that resolve to one name
	// are the real trouble, because the ledger cannot tell them apart
	sort.Slice(found, func(i, j int) bool {
		if found[i].Stamp != found[j].Stamp {
			return found[i].Stamp < found[j].Stamp
		}

		return found[i].Name < found[j].Name
	})

	for i := 1; i < len(found); i++ {
		if found[i].Name == found[i-1].Name {
			return nil, fmt.Errorf("two files resolve to %s, so the ledger could not tell them apart", found[i].Name)
		}
	}

	return found, nil
}

// classOf reads the slug back into the class typeorm generated: every
// dash-separated part gets a capital, and nothing else is touched - a slug
// already written as a class comes back as it was.
func classOf(slug string) string {
	var class strings.Builder
	for _, part := range strings.FieldsFunc(slug, func(r rune) bool { return r == '-' || r == '_' }) {
		class.WriteString(strings.ToUpper(part[:1]))
		class.WriteString(part[1:])
	}

	return class.String()
}
