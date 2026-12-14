package mysql

import (
	"slices"
	"strings"
	"testing"
)

func TestParseGrants(t *testing.T) {
	out := "GRANT USAGE ON *.* TO `u`@`%`\n" +
		"GRANT SHOW_ROUTINE ON *.* TO `u`@`%`\n" +
		"GRANT SELECT, SHOW VIEW, TRIGGER ON `my\\_shop`.* TO `u`@`%`\n" +
		"GRANT EVENT ON `other`.* TO `u`@`%`\n"
	g := parseGrants(out, "my_shop")
	if !g.hasGlobal("SHOW_ROUTINE") || !g.has("TRIGGER") || g.has("EVENT") || g.hasGlobal("SELECT") {
		t.Errorf("wrong grants: %+v", g)
	}
	if parseGrants(out, "myXshop").has("TRIGGER") {
		t.Error("an escaped _ matched any character")
	}
	all := parseGrants("GRANT ALL PRIVILEGES ON `shop%`.* TO `u`@`%`\n", "shop_test")
	if !all.has("TRIGGER") || all.hasGlobal("SELECT") {
		t.Errorf("wrong grants: %+v", all)
	}
}

func TestScanDump(t *testing.T) {
	dump := "INSERT INTO t VALUES ('CREATE DEFINER=`evil`@`x` FUNCTION ');\n" +
		"/*!50003 CREATE*/ /*!50017 DEFINER=`app`@`%`*/ /*!50003 TRIGGER `trg` BEFORE INSERT ON `t` FOR EACH ROW SET @a=1 */;;\n" +
		"CREATE DEFINER=`root`@`localhost` PROCEDURE `p`()\n" +
		"/*!50013 DEFINER=`app`@`%` SQL SECURITY DEFINER */\n"
	found, err := scanDump(strings.NewReader(dump))
	if err != nil {
		t.Fatal(err)
	}
	if !found.triggerOrFunction || !slices.Equal(found.definers, []string{"app@%", "root@localhost"}) {
		t.Errorf("found %+v", found)
	}
}
