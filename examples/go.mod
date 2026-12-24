module github.com/apsis-io/velocity/examples

go 1.27.5

require (
	github.com/apsis-io/velocity v0.21.0
	github.com/apsis-io/velocity/teleos v0.0.0-00010101000000-000000000000
)

require github.com/puzpuzpuz/xsync/v4 v4.5.1 // indirect

replace github.com/apsis-io/velocity => ../

replace github.com/apsis-io/velocity/teleos => ../teleos
