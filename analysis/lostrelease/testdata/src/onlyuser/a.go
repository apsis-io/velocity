// Package onlyuser imports a marked library and none of velocity's own
// packages. The import gate used to skip it — a user directive reaching
// across packages as a fact still owes this file the walk.
package onlyuser

import "thirdparty"

func leaked() {
	t, _ := thirdparty.Draw() // want "t returned by thirdparty.Draw is not released on all paths"
	_ = t
} // want "this return statement may be reached without releasing t acquired on line [0-9]+"
