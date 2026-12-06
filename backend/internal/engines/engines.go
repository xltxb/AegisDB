// Package engines is the one catalogue of database engines the gateway knows: what
// each one is called, which wire protocol reaches it, which review dialect its SQL
// is checked against, and what an engine label stored on a connection resolves to.
//
// A connection's Engine is free text: picked from the console's dropdown (the
// label), imported from a CSV (whatever the file said), or left over from an older
// release. Every package used to read that text with its own chain of substring
// checks, and the chains disagreed: PolarDB for PostgreSQL was PostgreSQL to the
// driver but MySQL to table listing, SQL review, schema diff and the AI sanitiser;
// a bare "aurora" connected over MySQL but could not load its table tree. Resolve
// is now the only reader; everything else asks it.
//
// The console's frontend/src/lib/engines.ts mirrors this catalogue (ids, labels,
// families, in order). TestFrontendCatalogueMatches keeps the two in step.
package engines

import "strings"

// Family is the wire protocol an engine speaks, which decides the driver and most
// of the gateway's per-engine behaviour. "" means the gateway cannot reach it.
type Family string

const (
	FamilyNone     Family = ""
	FamilyMySQL    Family = "mysql"
	FamilyPostgres Family = "postgres"
	FamilyOracle   Family = "oracle"
	// MongoDB has its own judgement dialect but no driver yet: it resolves to a
	// family so its commands are judged as Mongo, and the gateway refuses to run
	// them rather than treating it as unknown.
	FamilyMongo Family = "mongo"
)

// Review dialects (internal/review). They differ from families where a product
// rejects DDL its protocol family accepts: TiDB refuses some MySQL DDL, DWS is a
// distributed warehouse with its own table options.
const (
	ReviewMySQL   = "mysql"
	ReviewTiDB    = "tidb"
	ReviewDWS     = "dws"
	ReviewOracle  = "oracle"
	ReviewGeneric = "generic"
)

// Product ids. They are what the console stores for a connection picked from the
// dropdown (lower-cased label ids), and what code asks about when one product of
// a family behaves differently from the rest (TiDB's KILL syntax, MariaDB's
// timeout variable, Aurora's replica lag).
const (
	MySQL     = "mysql"
	PolarDB   = "polardb"
	Aurora    = "aurora"
	TiDB      = "tidb"
	MariaDB   = "mariadb"
	Postgres  = "postgres"
	PolarDBPG = "polardb-postgres"
	DWS       = "dws"
	Oracle    = "oracle"
	MongoDB   = "mongodb"
)

// Engine is one catalogue entry.
type Engine struct {
	// ID is the canonical product id ("" for an unrecognised label).
	ID string
	// Label is what the console's dropdown shows. Empty for entries the console
	// does not offer (they exist so stored labels still resolve).
	Label  string
	Family Family
	// Review is the SQL review dialect.
	Review string
	// DefaultPort is the port assumed when a connection gives none.
	DefaultPort int
}

// Offered reports whether the console offers this engine for new connections.
func (e Engine) Offered() bool {
	return e.Label != "" && e.Family != FamilyNone && e.Family != FamilyMongo
}

// Drivable reports whether the gateway can execute against this engine.
func (e Engine) Drivable() bool {
	switch e.Family {
	case FamilyMySQL, FamilyPostgres, FamilyOracle:
		return true
	}
	return false
}

// catalogue lists every known engine, offered ones in dropdown order first.
var catalogue = []Engine{
	{ID: MySQL, Label: "MySQL", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306},
	{ID: PolarDB, Label: "PolarDB", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306},
	{ID: Aurora, Label: "Aurora MySQL", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306},
	{ID: TiDB, Label: "TiDB", Family: FamilyMySQL, Review: ReviewTiDB, DefaultPort: 4000},
	{ID: MariaDB, Label: "MariaDB", Family: FamilyMySQL, Review: ReviewMySQL, DefaultPort: 3306},
	{ID: Postgres, Label: "PostgreSQL", Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 5432},
	{ID: DWS, Label: "GaussDB (DWS)", Family: FamilyPostgres, Review: ReviewDWS, DefaultPort: 8000},
	{ID: Oracle, Label: "Oracle", Family: FamilyOracle, Review: ReviewOracle, DefaultPort: 1521},
	// Not offered in the dropdown, but stored labels must still resolve.
	{ID: PolarDBPG, Family: FamilyPostgres, Review: ReviewGeneric, DefaultPort: 5432},
	{ID: MongoDB, Family: FamilyMongo, Review: ReviewGeneric, DefaultPort: 27017},
}

// All returns the catalogue, offered engines first in dropdown order.
func All() []Engine { return append([]Engine(nil), catalogue...) }

// ByID returns the entry for a product id.
func ByID(id string) (Engine, bool) {
	for _, e := range catalogue {
		if e.ID == id {
			return e, true
		}
	}
	return Engine{}, false
}

// Resolve maps an engine label, as stored on a connection, to its catalogue
// entry. An unrecognised label resolves to an Engine with no ID and FamilyNone,
// whose Review is generic.
//
// Labels are free text and can carry more than one product word, so the order of
// the checks is the contract:
//   - Oracle and MongoDB first: nothing else mentions them.
//   - PostgreSQL markers before MySQL ones: PolarDB and Aurora ship both a MySQL
//     and a PostgreSQL edition, and "PolarDB for PostgreSQL" must not reach the
//     MySQL driver, where it cannot even connect.
//   - Within the MySQL family the specific products before plain "mysql":
//     "Aurora MySQL" and "PolarDB MySQL" are Aurora and PolarDB, not MySQL.
func Resolve(label string) Engine {
	e := strings.ToLower(strings.TrimSpace(label))
	pick := func(id string) Engine {
		en, _ := ByID(id)
		return en
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(e, w) {
				return true
			}
		}
		return false
	}
	switch {
	case e == "":
		return Engine{Review: ReviewGeneric}
	case has("oracle"):
		return pick(Oracle)
	case has("mongo"):
		return pick(MongoDB)
	case has("postgre", "dws", "gauss"):
		switch {
		case has("dws", "gauss"):
			return pick(DWS)
		case has("polardb"):
			return pick(PolarDBPG)
		}
		return pick(Postgres)
	case has("tidb"):
		return pick(TiDB)
	case has("mariadb"):
		return pick(MariaDB)
	case has("aurora"):
		return pick(Aurora)
	case has("polardb"):
		return pick(PolarDB)
	case has("mysql"):
		return pick(MySQL)
	}
	return Engine{Review: ReviewGeneric}
}

// FamilyOf is Resolve(label).Family.
func FamilyOf(label string) Family { return Resolve(label).Family }

// Is reports whether a label resolves to the given product id.
func Is(label, id string) bool { return Resolve(label).ID == id }
