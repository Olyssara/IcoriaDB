package pg

import (
	"testing"
)

func TestQuery_psqlMetaDescriptions(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "CREATE TABLE psql_meta (id INT PRIMARY KEY)", "CREATE TABLE", 'I')

	attributeQuery := `SELECT a.attname,
  pg_catalog.format_type(a.atttypid, a.atttypmod),
  a.attnotnull, a.attidentity, a.attgenerated, a.attstorage,
  a.attcompression, a.attstattarget, pg_catalog.col_description(a.attrelid, a.attnum)
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = 'psql_meta' AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`
	h.send(qSimple(t, attributeQuery))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 11 {
		t.Fatalf("kolom pg_attribute \\d+ = %d, mau 11", len(fields))
	}
	h.expect(MsgDataRow)
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	databaseQuery := `SELECT d.datname, pg_catalog.pg_get_userbyid(d.datdba),
  pg_catalog.pg_encoding_to_char(d.encoding), d.datcollate, d.datctype,
  d.daticulocale, CASE d.datlocprovider WHEN 'c' THEN 'libc' END, d.datacl
FROM pg_catalog.pg_database d ORDER BY 1`
	h.send(qSimple(t, databaseQuery))
	fields = decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 8 {
		t.Fatalf("kolom pg_database \\l = %d, mau 8", len(fields))
	}
	h.expect(MsgDataRow)
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}
