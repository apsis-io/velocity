package mem_test

import (
	"fmt"

	"github.com/apsis-io/velocity/mem"
)

func ExampleRO() {
	raw := []byte("host=api.example.com;port=8443")

	for pair := range mem.SplitSeq(mem.B(raw), mem.S(";")) {
		k, v, ok := mem.Cut(pair, mem.S("="))
		if !ok {
			continue
		}

		if k.EqualString("port") {
			port, _ := mem.ParseUint(v, 10, 16)
			fmt.Printf("%s=%d\n", k.StringCopy(), port)
		} else {
			fmt.Printf("%s=%s\n", k.StringCopy(), v.StringCopy())
		}
	}
	// Output:
	// host=api.example.com
	// port=8443
}

func ExampleRW_SplitAt() {
	buf := mem.AllocRW(8)
	left, right := buf.SplitAt(4)

	left.CopyFrom(mem.S("head"))
	right.CopyFrom(mem.S("tail"))

	fmt.Println(buf.RO().StringCopy())
	// Output:
	// headtail
}
