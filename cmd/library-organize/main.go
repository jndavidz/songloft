// library-organize 是统一音乐库的手动整理 CLI：对 staging 来源目录执行
// 准入门禁、确定性补标签、预排路径并移入待入库区（不合规进 quarantine）。
//
// 用法：
//
//	library-organize --music /volume1/music --source all
//	library-organize --music /volume1/music --source musicdl,manual --json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"songloft/internal/library"
)

func main() {
	var (
		musicDir = flag.String("music", os.Getenv("MUSIC_PATH"), "音乐库根目录（music_path）")
		sources  = flag.String("source", "all", "staging 来源子目录：all 或逗号分隔的 musicdl,songloft,cloud,manual")
		jsonOut  = flag.Bool("json", false, "以 JSON 输出结果")
	)
	flag.Parse()
	if strings.TrimSpace(*musicDir) == "" {
		fmt.Fprintln(os.Stderr, "error: --music 或 MUSIC_PATH 必须提供")
		os.Exit(2)
	}
	if _, err := os.Stat(*musicDir); err != nil {
		fmt.Fprintf(os.Stderr, "error: music dir unavailable: %v\n", err)
		os.Exit(2)
	}

	organizer := library.NewOrganizer(*musicDir)
	var list []string
	if strings.TrimSpace(*sources) == "all" {
		list = library.SourceNames
	} else {
		for _, part := range strings.Split(*sources, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if !library.IsSourceName(s) {
				fmt.Fprintf(os.Stderr, "error: unknown source %q (want all or %s)\n", s, strings.Join(library.SourceNames, ","))
				os.Exit(2)
			}
			list = append(list, s)
		}
	}

	ctx := context.Background()
	var all []library.FileResult
	hadError := false
	for _, source := range list {
		results, err := organizer.ProcessSource(ctx, source)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: process %s: %v\n", source, err)
			hadError = true
		}
		all = append(all, results...)
	}

	counts := map[string]int{}
	for _, r := range all {
		counts[r.Status]++
		if r.Status == library.ResultError {
			hadError = true
		}
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"results": all, "counts": counts})
	} else {
		for _, r := range all {
			line := fmt.Sprintf("%s %s", r.Status, r.File)
			if r.FinalPath != "" {
				line += " -> " + r.FinalPath
			}
			if r.Error != "" {
				line += " (" + r.Error + ")"
			}
			if len(r.Rules) > 0 && r.Status == library.ResultQuarantined {
				line += " [" + r.Rules[0].Rule + "]"
			}
			fmt.Println(line)
		}
		fmt.Printf("pending=%d duplicate=%d quarantined=%d conflict=%d ignored=%d error=%d\n",
			counts[library.ResultPending], counts[library.ResultDuplicate], counts[library.ResultQuarantined],
			counts[library.ResultConflict], counts[library.ResultIgnored], counts[library.ResultError])
	}
	if hadError {
		os.Exit(1)
	}
}
