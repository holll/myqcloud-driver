package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/holll/myqcloud-driver/pkg/driver"
	"github.com/spf13/cobra"
)

type app struct {
	bucket, region string
	json           bool
}

// Execute runs one CLI invocation and returns its exit status.
func Execute(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	a := &app{bucket: os.Getenv("COS_BUCKET"), region: os.Getenv("COS_REGION")}
	root := a.root(version)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetArgs(args)
	if err := root.ExecuteContext(ctx); err != nil {
		if jsonRequested(args) || a.json {
			_ = json.NewEncoder(stderr).Encode(struct {
				Error string `json:"error"`
			}{err.Error()})
		} else {
			fmt.Fprintln(stderr, "错误:", text(err.Error()))
		}
		return 1
	}
	return 0
}

func jsonRequested(args []string) bool {
	requested := false
	for _, s := range args {
		if s == "--" {
			break
		}
		if s == "--json" {
			requested = true
		} else if value, ok := strings.CutPrefix(s, "--json="); ok {
			if enabled, err := strconv.ParseBool(value); err == nil {
				requested = enabled
			}
		}
	}
	return requested
}

func (a *app) root(version string) *cobra.Command {
	root := &cobra.Command{
		Use: "myqcloud-driver", Short: "腾讯云 COS 对象存储命令行工具", Version: version,
		SilenceUsage: true, SilenceErrors: true,
	}
	flags := root.PersistentFlags()
	flags.StringVar(&a.bucket, "bucket", a.bucket, "存储桶全名（默认 COS_BUCKET）")
	flags.StringVar(&a.region, "region", a.region, "地域（默认 COS_REGION）")
	flags.BoolVar(&a.json, "json", false, "以 JSON 输出结果（错误输出到 stderr）")
	root.AddCommand(a.buckets(), a.info(), a.list(), a.stat(), a.mkdir(), a.copy(false), a.copy(true), a.rename(),
		a.remove(), a.search(), a.upload(), a.download(), a.restore(), a.share(), &cobra.Command{
			Use: "version", Short: "显示程序版本", Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return a.emit(cmd, map[string]string{"version": version}, func(w io.Writer) error { return line(w, version) })
			},
		})
	return root
}

func (a *app) client(bucketRequired bool) (*driver.Client, error) {
	cfg := driver.Config{
		SecretID: os.Getenv("COS_SECRET_ID"), SecretKey: os.Getenv("COS_SECRET_KEY"),
		SessionToken: os.Getenv("COS_SESSION_TOKEN"),
	}
	if bucketRequired {
		if a.bucket == "" || a.region == "" {
			return nil, errors.New("请设置 COS_BUCKET 和 COS_REGION，或指定 --bucket 和 --region")
		}
		cfg.Bucket, cfg.Region = a.bucket, a.region
	}
	return driver.New(cfg)
}

func (a *app) emit(cmd *cobra.Command, value any, human func(io.Writer) error) error {
	if a.json {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(value)
	}
	return human(cmd.OutOrStdout())
}

func (a *app) count(cmd *cobra.Command, n int, action string) error {
	return a.emit(cmd, map[string]int{"count": n}, func(w io.Writer) error { return line(w, fmt.Sprintf("%s: %d 项", action, n)) })
}

func (a *app) keyResult(cmd *cobra.Command, key, action string) error {
	return a.emit(cmd, map[string]string{"key": key}, func(w io.Writer) error { return line(w, action+": "+text(key)) })
}

// A leading slash is CLI syntax; the rest is the literal COS key.
func key(s string) string { return strings.TrimPrefix(s, "/") }

func prefix(s string) string {
	s = key(s)
	if s != "" && !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

func object(s string) (string, error) {
	s = key(s)
	if s == "" {
		return "", errors.New("请指定对象键，不能使用存储桶根目录")
	}
	return s, nil
}

func basename(s string) string { return s[strings.LastIndexByte(s, '/')+1:] }

func text(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(s)
	}
	return s
}

func line(w io.Writer, s string) error {
	_, err := fmt.Fprintln(w, s)
	return err
}

func (a *app) buckets() *cobra.Command {
	return &cobra.Command{Use: "buckets", Short: "列出凭据可访问的存储桶", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client(false)
			if err != nil {
				return err
			}
			bs, err := c.Buckets(cmd.Context())
			if err != nil {
				return err
			}
			return a.emit(cmd, bs, func(w io.Writer) error {
				table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
				fmt.Fprintln(table, "BUCKET\tREGION\tCREATED")
				for _, b := range bs {
					fmt.Fprintf(table, "%s\t%s\t%s\n", text(b.Name), text(b.Region), text(b.CreationDate))
				}
				return table.Flush()
			})
		},
	}
}

func (a *app) info() *cobra.Command {
	return &cobra.Command{Use: "info", Short: "检查所选存储桶是否可访问", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client(true)
			if err != nil {
				return err
			}
			b, err := c.Info(cmd.Context())
			if err != nil {
				return err
			}
			return a.emit(cmd, b, func(w io.Writer) error { return line(w, b.Name+" ("+b.Region+")") })
		},
	}
}

func printEntries(w io.Writer, entries []driver.Object, long bool) error {
	if !long {
		for _, entry := range entries {
			if err := line(w, text(entry.Key)); err != nil {
				return err
			}
		}
		return nil
	}
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "TYPE\tSIZE\tMODIFIED\tKEY")
	for _, entry := range entries {
		kind, size := "object", strconv.FormatInt(entry.Size, 10)
		if entry.IsPrefix {
			kind, size = "prefix", "-"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", kind, size, text(entry.LastModified), text(entry.Key))
	}
	return table.Flush()
}

func (a *app) list() *cobra.Command {
	var long, recursive bool
	var limit int
	var marker string
	cmd := &cobra.Command{Use: "ls [dir]", Short: "列出一页对象或目录", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := ""
			if len(args) != 0 {
				p = prefix(args[0])
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			page, err := c.List(cmd.Context(), p, marker, limit, recursive)
			if err != nil {
				return err
			}
			return a.emit(cmd, page, func(w io.Writer) error {
				if err := printEntries(w, page.Entries, long); err != nil {
					return err
				}
				if page.NextMarker != "" {
					_, err := fmt.Fprintf(cmd.ErrOrStderr(), "还有下一页，--marker 的值: %s\n", text(page.NextMarker))
					return err
				}
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&long, "long", "l", false, "显示大小和修改时间")
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "列出前缀下的所有层级（仍按页返回）")
	cmd.Flags().IntVar(&limit, "limit", 100, "每页条数（1–1000）")
	cmd.Flags().StringVar(&marker, "marker", "", "上页返回的游标（原样传递）")
	return cmd
}

func (a *app) stat() *cobra.Command {
	return &cobra.Command{Use: "stat <object>", Short: "查看对象元数据", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := object(args[0])
			if err != nil {
				return err
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			obj, err := c.Stat(cmd.Context(), k)
			if err != nil {
				return err
			}
			return a.emit(cmd, obj, func(w io.Writer) error {
				var details strings.Builder
				fmt.Fprintf(&details, "KEY: %s\nSIZE: %d\nMODIFIED: %s\nETAG: %s\nSTORAGE CLASS: %s",
					text(obj.Key), obj.Size, text(obj.LastModified), text(obj.ETag), text(obj.StorageClass))
				if obj.StorageTier != "" {
					fmt.Fprintf(&details, "\nSTORAGE TIER: %s", text(obj.StorageTier))
				}
				if obj.Restore != "" {
					fmt.Fprintf(&details, "\nRESTORE: %s", text(obj.Restore))
				}
				if obj.RestoreDetails != "" {
					fmt.Fprintf(&details, "\nRESTORE DETAILS: %s", text(obj.RestoreDetails))
				}
				return line(w, details.String())
			})
		},
	}
}

func (a *app) mkdir() *cobra.Command {
	cmd := &cobra.Command{Use: "mkdir <dir>", Short: "创建 COS 目录标记", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := prefix(args[0])
			if p == "" {
				return errors.New("不必创建存储桶根目录")
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			if err := c.Mkdir(cmd.Context(), p); err != nil {
				return err
			}
			return a.keyResult(cmd, p, "目录已就绪")
		},
	}
	cmd.Flags().BoolP("parents", "p", false, "兼容用法；COS 无须逐级创建父目录")
	return cmd
}

func copyTarget(src, raw string) (string, error) {
	dst := key(raw)
	if strings.HasSuffix(raw, "/") {
		name := basename(src)
		if name == "" {
			return "", errors.New("源对象没有可追加的文件名，请指定完整目标键")
		}
		dst += name
	}
	if dst == "" || dst == src {
		return "", errors.New("目标对象键不能为空，也不能与源对象相同")
	}
	return dst, nil
}

func (a *app) copy(move bool) *cobra.Command {
	use, short := "cp <source> <destination>", "复制单个对象"
	if move {
		use, short = "mv <source> <destination>", "移动单个对象（先复制再删除）"
	}
	return &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := object(args[0])
			if err != nil {
				return err
			}
			dst, err := copyTarget(src, args[1])
			if err != nil {
				return err
			}
			return a.copyObject(cmd, src, dst, move)
		},
	}
}

func (a *app) rename() *cobra.Command {
	return &cobra.Command{Use: "rename <object> <new-name>", Short: "在同一前缀内重命名对象", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, err := object(args[0])
			if err != nil {
				return err
			}
			name := args[1]
			if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || strings.HasSuffix(src, "/") {
				return errors.New("rename 仅支持普通对象；新名称不可包含 /，也不可为 . 或 ..")
			}
			return a.copyObject(cmd, src, src[:strings.LastIndexByte(src, '/')+1]+name, true)
		},
	}
}

func (a *app) copyObject(cmd *cobra.Command, src, dst string, move bool) error {
	if src == dst {
		return errors.New("源对象与目标对象相同")
	}
	c, err := a.client(true)
	if err != nil {
		return err
	}
	message := "已复制"
	if move {
		err = c.Move(cmd.Context(), src, dst)
		message = "已移动"
	} else {
		err = c.Copy(cmd.Context(), src, dst)
	}
	if err != nil {
		return err
	}
	return a.keyResult(cmd, dst, message)
}

func (a *app) remove() *cobra.Command {
	var recursive, force bool
	cmd := &cobra.Command{Use: "rm <path>", Short: "删除对象；递归删除前缀需要 -r --force", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := object(args[0])
			if err != nil {
				return err
			}
			if recursive {
				if strings.Trim(k, "/") == "" {
					return errors.New("禁止递归删除存储桶根目录")
				}
				if !force {
					return errors.New("递归删除前缀须显式指定 --force")
				}
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			if recursive {
				n, err := c.DeletePrefix(cmd.Context(), k)
				if err != nil {
					return err
				}
				return a.count(cmd, n, "已确认删除")
			}
			if err := c.Delete(cmd.Context(), k); err != nil {
				return err
			}
			return a.keyResult(cmd, k, "已提交删除")
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "按目录前缀递归删除")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "确认递归删除")
	return cmd
}

func (a *app) search() *cobra.Command {
	var dir string
	var limit int
	cmd := &cobra.Command{Use: "search <keyword>", Short: "分页扫描前缀，按文件名查找（不区分大小写）", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] == "" || limit < 1 || limit > 10000 {
				return errors.New("关键字不能为空，--limit 须在 1 到 10000 之间")
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			keyword := strings.ToLower(args[0])
			found := make([]driver.Object, 0, min(limit, 100))
			finished := errors.New("已达到搜索结果上限")
			err = c.Walk(cmd.Context(), prefix(dir), func(o driver.Object) error {
				if strings.Contains(strings.ToLower(basename(o.Key)), keyword) {
					found = append(found, o)
					if len(found) == limit {
						return finished
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, finished) {
				return err
			}
			return a.emit(cmd, found, func(w io.Writer) error { return printEntries(w, found, true) })
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "/", "只扫描此目录前缀")
	cmd.Flags().IntVar(&limit, "limit", 100, "最多返回的匹配条数")
	return cmd
}

func (a *app) upload() *cobra.Command {
	var opts driver.UploadOptions
	var partSizeMiB int64
	var noProgress bool
	cmd := &cobra.Command{Use: "upload <local> <remote>", Short: "上传文件或目录内容到 COS", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Concurrency < 1 {
				return errors.New("分片并发数须为 1–16")
			}
			if partSizeMiB < 1 || partSizeMiB > 5120 {
				return errors.New("--part-size-mib 须为 1–5120")
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			uploadOpts := opts
			uploadOpts.PartSize = partSizeMiB << 20
			uploadOpts.Progress = a.transferProgress(cmd.ErrOrStderr(), "上传", noProgress)
			n, err := c.UploadWithOptions(cmd.Context(), args[0], key(args[1]), uploadOpts)
			if err != nil {
				return fmt.Errorf("上传失败（已完成 %d 个文件）: %w", n, err)
			}
			return a.count(cmd, n, "已上传文件")
		},
	}
	cmd.Flags().StringVar(&opts.StorageClass, "storage-class", "", "存储类型，如 STANDARD_IA、ARCHIVE、DEEP_ARCHIVE、INTELLIGENT_TIERING（默认由 COS 决定）")
	cmd.Flags().IntVar(&opts.Concurrency, "concurrency", driver.DefaultUploadConcurrency, "单个大文件的分片并发数（1–16，1 为串行）")
	cmd.Flags().Int64Var(&partSizeMiB, "part-size-mib", driver.DefaultUploadPartSize>>20, "首选分片大小（MiB，1–5120；仅用于大于 32 MiB 的文件）")
	cmd.Flags().BoolVar(&noProgress, "no-progress", false, "不显示进度条（JSON 模式和非终端自动禁用）")
	return cmd
}

func (a *app) restore() *cobra.Command {
	var days int
	var tier string
	cmd := &cobra.Command{Use: "restore <object>", Short: "提交归档对象的恢复请求（不等待完成）", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := object(args[0])
			if err != nil {
				return err
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			status, err := c.Restore(cmd.Context(), k, days, tier)
			if err != nil {
				return err
			}
			result := struct {
				Key        string `json:"key"`
				HTTPStatus int    `json:"http_status"`
			}{k, status}
			return a.emit(cmd, result, func(w io.Writer) error {
				return line(w, fmt.Sprintf("COS 已接受恢复请求（HTTP %d）: %s；用 stat 确认可读后再下载", status, text(k)))
			})
		},
	}
	cmd.Flags().IntVar(&days, "days", 1, "临时副本保留天数（1–365；智能分层归档层用 0，不创建临时副本）")
	cmd.Flags().StringVar(&tier, "tier", "Standard", "恢复模式：Standard、Bulk、Expedited（深度归档不支持 Expedited）")
	return cmd
}

func (a *app) download() *cobra.Command {
	var opts driver.DownloadOptions
	var noProgress bool
	cmd := &cobra.Command{Use: "download <remote> [local]", Short: "下载对象或指定前缀下的文件", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			k := key(args[0])
			if !opts.Recursive && (k == "" || strings.HasSuffix(k, "/")) {
				return errors.New("下载目录前缀请指定 -r；单对象下载须提供文件键")
			}
			local := "."
			if len(args) == 2 {
				local = args[1]
				if local == "" {
					return errors.New("本地目标不能为空")
				}
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			downloadOpts := opts
			downloadOpts.Progress = a.transferProgress(cmd.ErrOrStderr(), "下载", noProgress)
			n, err := c.DownloadWithOptions(cmd.Context(), k, local, downloadOpts)
			if err != nil {
				return fmt.Errorf("下载失败（已完成 %d 个文件）: %w", n, err)
			}
			return a.count(cmd, n, "已下载文件")
		},
	}
	cmd.Flags().BoolVarP(&opts.Recursive, "recursive", "r", false, "递归下载前缀到本地目录")
	cmd.Flags().BoolVar(&opts.Overwrite, "overwrite", false, "允许覆盖现有本地文件")
	cmd.Flags().BoolVar(&noProgress, "no-progress", false, "不显示进度条（JSON 模式和非终端自动禁用）")
	return cmd
}

func (a *app) share() *cobra.Command {
	var expires time.Duration
	cmd := &cobra.Command{Use: "share <object>", Short: "生成临时下载链接（不修改对象权限）", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := object(args[0])
			if err != nil {
				return err
			}
			c, err := a.client(true)
			if err != nil {
				return err
			}
			u, err := c.Presign(cmd.Context(), k, expires)
			if err != nil {
				return err
			}
			return a.emit(cmd, map[string]string{"url": u}, func(w io.Writer) error { return line(w, u) })
		},
	}
	cmd.Flags().DurationVar(&expires, "expires", 15*time.Minute, "链接签名有效期（例：30m、2h）")
	return cmd
}
