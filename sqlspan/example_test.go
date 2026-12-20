package sqlspan_test

import (
	"fmt"

	"github.com/paulourio/bqlang/sqlspan"
)

func ExampleScan() {
	src := "SELECT 'a;b';\n-- note\nSELECT 2;\n"

	lay, err := sqlspan.Scan(src)
	if err != nil {
		fmt.Println(err)

		return
	}

	for _, s := range lay.Tokens {
		fmt.Printf("%s %q\n", s.Kind, src[s.Start:s.End])
	}
	for _, s := range lay.Statements {
		fmt.Printf("%s %q\n", s.Kind, src[s.Start:s.End])
	}
	// Output:
	// literal "'a;b'"
	// comment "-- note"
	// statement "SELECT 'a;b'"
	// statement "SELECT 2"
}
