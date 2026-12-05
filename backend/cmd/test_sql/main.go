package main

import (
    "database/sql"
    "fmt"
    _ "github.com/go-sql-driver/mysql"
)

type TrendRow struct {
    Date           string
    GeneratedCount int64
    CostPoints     int64
}

func main() {
    dsn := "gpt2api:H1RHlsQm2c4lLkgeAbPLws1yLSjSr-SL@tcp(127.0.0.1:1314)/klein_ai?charset=utf8mb4&parseTime=True&loc=Local"
    db, err := sql.Open("mysql", dsn)
    if err != nil { fmt.Println("Connect error:", err); return }
    defer db.Close()
    rows, err := db.Query("SELECT DATE(created_at) AS date, COUNT(1) AS generated_count, COALESCE(SUM(cost_points), 0) AS cost_points FROM generation_task WHERE deleted_at IS NULL AND created_at >= DATE_SUB(CURDATE(), INTERVAL 6 DAY) GROUP BY DATE(created_at) ORDER BY DATE(created_at) ASC")
    if err != nil { fmt.Println("Query error:", err); return }
    defer rows.Close()
    for rows.Next() {
        var r TrendRow
        if err := rows.Scan(&r.Date, &r.GeneratedCount, &r.CostPoints); err != nil { fmt.Println("Scan error:", err); return }
        fmt.Printf("date=%s, generated=%d, cost=%d\n", r.Date, r.GeneratedCount, r.CostPoints)
    }
}
