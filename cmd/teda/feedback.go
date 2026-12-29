package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"
	_ "time/tzdata"

	"teda/internal/feedback"
)

const feedbackHelp = "teda feedback export --registration ID --batch ID --out DIR [--timezone UTC]\n"

func runFeedback(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := fmt.Fprint(out, feedbackHelp)
		return err
	}
	if args[0] != "export" {
		return errors.New("未知反馈命令，输入 teda feedback help 查看用法")
	}
	set := newFlagSet("feedback export")
	registration := set.String("registration", "", "受信登记标识")
	batch := set.String("batch", "", "统计批次标识")
	output := set.String("out", "", "工作区外尚不存在的绝对目录")
	zone := set.String("timezone", "UTC", "IANA 时区名称")
	if err := set.Parse(args[1:]); err != nil || set.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			_, err = fmt.Fprint(out, feedbackHelp)
			return err
		}
		return errors.New("反馈导出参数错误，输入 teda feedback help 查看用法")
	}
	location, err := time.LoadLocation(*zone)
	if err != nil || *zone == "" || *zone == "Local" {
		return errors.New("请指定有效的 IANA 时区名称")
	}
	count, err := feedback.ExportHost(ctx, *registration, *output, feedback.ExportOptions{Batch: *batch, Location: location})
	switch {
	case errors.Is(err, feedback.ErrDisabled):
		return errors.New("反馈采集未配置")
	case errors.Is(err, feedback.ErrNotReady):
		return errors.New("该受信登记尚无反馈采集记录")
	case errors.Is(err, feedback.ErrDenied):
		return errors.New("反馈导出未获授权，或目标目录不可用")
	case err != nil:
		return errors.New("反馈导出失败，请核对受信登记与导出参数")
	}
	_, err = fmt.Fprintf(out, "已导出 points.csv、asks.csv、links.csv、updates.csv。未投影委托数 %d。\n", count)
	return err
}
