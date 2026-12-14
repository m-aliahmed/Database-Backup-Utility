package postgres

import (
	"strings"
	"testing"
)

// As printed by pg_restore --list --verbose.
const listing = `;
; Archive created at 2026-12-14
3459; 0 0 ENCODING - ENCODING 
222; 1259 16400 TABLE public orders postgres
221; 1259 16388 TABLE public My Users postgres
220; 1259 16387 SEQUENCE public users_id_seq postgres
;	depends on: 221
230; 1259 16420 VIEW public My View postgres
;	depends on: 221
3455; 0 16388 TABLE DATA public My Users postgres
;	depends on: 221
3300; 2606 16397 CONSTRAINT public My Users users_pkey postgres
;	depends on: 221
3303; 1259 16411 INDEX public orders_u postgres
;	depends on: 222
3304; 2606 16406 FK CONSTRAINT public orders orders_fk postgres
;	depends on: 221 222 3300
`

func ids(entries []entry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.kind)
	}
	return strings.Join(out, ", ")
}

func TestSelectEntries(t *testing.T) {
	entries := parseList(listing)
	users := []tableName{{"public", "My Users"}}

	// Nothing else is in the target.
	got, err := selectEntries(entries, users, func(string) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if want := "TABLE, SEQUENCE, TABLE DATA, CONSTRAINT"; ids(got) != want {
		t.Errorf("selected %s, want %s", ids(got), want)
	}

	// The view and the table that refers to this one are.
	got, err = selectEntries(entries, users, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if want := "TABLE, SEQUENCE, VIEW, TABLE DATA, CONSTRAINT, FK CONSTRAINT"; ids(got) != want {
		t.Errorf("selected %s, want %s", ids(got), want)
	}
	drop := `ALTER TABLE "public"."orders" DROP CONSTRAINT IF EXISTS "orders_fk"; ` +
		`DROP VIEW IF EXISTS "public"."My View"; DROP TABLE IF EXISTS "public"."My Users"`
	if s := dropStatements(got, users); s != drop {
		t.Errorf("drop statements:\n got %s\nwant %s", s, drop)
	}

	_, err = selectEntries(entries, []tableName{{"public", "My"}}, func(string) bool { return true })
	if err == nil || !strings.Contains(err.Error(), "public.My Users") {
		t.Errorf("part of a name: %v", err)
	}
}
