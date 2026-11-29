module honkerbench

go 1.27

require github.com/russellromney/honker-go v0.0.0

require github.com/mattn/go-sqlite3 v1.14.48 // indirect

// build.sh makes ../honker-go: honker's Go binding at v0.6.0, with one change.
replace github.com/russellromney/honker-go => ../honker-go
