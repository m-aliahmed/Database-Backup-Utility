package mysql

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func TestCutter(t *testing.T) {
	dump := `SET FOREIGN_KEY_CHECKS=0;
--
-- Table structure for table ` + "`orders`" + `
--
CREATE TABLE orders;
--
-- Table structure for table ` + "`od``d`" + `
--
CREATE TABLE odd;
--
-- Dumping data for table ` + "`od``d`" + `
--
INSERT INTO odd VALUES ('-- Table structure for table ` + "`orders`" + `');
DELIMITER ;;
CREATE TRIGGER x
-- Table structure for table ` + "`orders`" + `
TRIGGER END ;;
DELIMITER ;
--
-- Dumping routines for database 'd'
--
DELIMITER ;;
CREATE PROCEDURE p()
-- Table structure for table ` + "`od``d`" + `
PROCEDURE END ;;
DELIMITER ;
/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */;
-- Dump completed
`
	c := newCutter(strings.NewReader(dump), []string{"od`d"})
	out, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)
	for _, want := range []string{"FOREIGN_KEY_CHECKS", "CREATE TABLE odd", "INSERT INTO odd", "TRIGGER END", "SET TIME_ZONE", "Dump completed"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"CREATE TABLE orders", "PROCEDURE"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("contains %q:\n%s", unwanted, got)
		}
	}
	if !slices.Equal(c.found, []string{"orders", "od`d"}) {
		t.Errorf("found %q", c.found)
	}
}
