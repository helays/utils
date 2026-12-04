package tableRotate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"helay.net/go/utils/v3/config"
	"helay.net/go/utils/v3/db/userDb"
	"helay.net/go/utils/v3/logger/ulogs"
	"helay.net/go/utils/v3/tools"
	"helay.net/go/utils/v3/tools/retention"
)

const dateFormat = "20060102150405"

var crond *cron.Cron

func init() {
	crond = cron.New()
	crond.Start()
}

func Close() error {
	crond.Stop()
	return nil
}

type CallbackParams struct {
	Tx       *gorm.DB
	SrcTable string
	DstTable string
}

// TableRotate db自动轮转配置
type TableRotate struct {
	Enable                  bool          `json:"enable" yaml:"enable" ini:"enable"` // 是否启用自动轮转
	Duration                time.Duration `json:"duration" yaml:"duration" ini:"duration"`
	Retry                   int           `json:"retry" yaml:"retry" ini:"retry"`                                                                // 重试次数
	WaitTime                time.Duration `json:"wait_time" yaml:"wait_time" ini:"wait_time"`                                                    // 重试等待时间
	Crontab                 string        `json:"crontab" yaml:"crontab" ini:"crontab"`                                                          // crontab 表达式 ,定时器和crontab二选一
	SplitTable              bool          `json:"split_table" yaml:"split_table" ini:"split_table"`                                              // 是否开启按天切分日志 ，开启后，自动回收数据 只会看表的保留数量，不开启，就看数据保留时长
	MaxTableRetention       int           `json:"max_table_retention" yaml:"max_table_retention" ini:"max_table_retention"`                      // 分表后，最大保留表的数量 -1 不限制
	TimeFormat              string        `json:"time_format" yaml:"time_format" ini:"time_format"`                                              // 时间格式
	SeqFields               []string      `json:"seq_fields" yaml:"seq_fields" ini:"seq_fields"`                                                 // 序列字段
	DataRetentionPeriod     int           `json:"data_retention_period" yaml:"data_retention_period" ini:"data_retention_period"`                // 数据保留时长 -1 不限制
	DataRetentionPeriodUnit string        `json:"data_retention_period_unit" yaml:"data_retention_period_unit" ini:"data_retention_period_unit"` // 数据保留时间单位 支持 second minute hour day month year
	FilterField             string        `json:"filter_field" yaml:"filter_field" ini:"filter_field"`                                           // 过滤字段 默认create_time
	tx                      *gorm.DB
	tableName               string

	splitCallback  func(p *CallbackParams) error // 分表回调
	rotateCallback func(p *CallbackParams) error // 轮转数据回调
}

func (r *TableRotate) SetSplitCallback(callback func(p *CallbackParams) error) {
	r.splitCallback = callback
}

func (r *TableRotate) SetRotateCallback(callback func(p *CallbackParams) error) {
	r.rotateCallback = callback
}

// AddTask 添加自动轮转任务
func (r *TableRotate) AddTask(ctx context.Context, tx *gorm.DB, tableName string) {
	if !r.Enable {
		return
	}
	if r.Duration <= 0 && r.Crontab == "" {
		return
	}
	r.Retry = tools.Ternary(r.Retry < 1, 3, r.Retry)
	r.WaitTime = tools.AutoTimeDuration(r.WaitTime, time.Second, 10*time.Second)

	ulogs.Log("【表自动轮转配置】", "数据库", tx.Dialector.Name(), tx.Migrator().CurrentDatabase(), tableName)
	ulogs.Log("【表自动轮转配置】", "周期策略", r.Crontab, r.Duration)
	if r.SplitTable {
		ulogs.Log("【表自动轮转配置】", "回收策略：", "分表", "最大保留数量", r.MaxTableRetention)
	} else {
		ulogs.Log("【表自动轮转配置】", "回收策略：", "数据", "数据保留时长", r.DataRetentionPeriod, r.DataRetentionPeriodUnit)
	}
	r.tx = tx
	r.tableName = tableName
	if r.TimeFormat == "" {
		r.TimeFormat = dateFormat
	}
	if r.Crontab != "" {
		go r.toCrontab(ctx)
		return
	}
	go r.toTicker(ctx)
}

// 通过 crontab方式运行
func (r *TableRotate) toCrontab(ctx context.Context) {
	eid, err := crond.AddFunc(r.Crontab, r.run)
	if err != nil {
		ulogs.Error("添加自动轮转任务失败", "表", r.tableName, "定时", r.Crontab)
		return
	}
	go func() {
		<-ctx.Done()      // 等待上下文取消
		crond.Remove(eid) // 移除任务
		ulogs.Log("【表自动轮转配置终止】", "crontab", "数据库", r.tx.Dialector.Name(), r.tx.Migrator().CurrentDatabase(), r.tableName)
	}()
}

// 通过 定时器方式运行
func (r *TableRotate) toTicker(ctx context.Context) {
	tck := time.NewTicker(r.Duration)
	defer tck.Stop()
	for {
		select {
		case <-ctx.Done():
			ulogs.Log("【表自动轮转配置终止】", "定时器", "数据库", r.tx.Dialector.Name(), r.tx.Migrator().CurrentDatabase(), r.tableName)
			return
		case <-tck.C:
			r.run()
		}
	}
}

func (r *TableRotate) run() {
	if r.SplitTable {
		r.runSplitTable()
		return
	}
	r.runRotateTableData()
}

// 分表
func (r *TableRotate) runSplitTable() {
	newTableName := r.tableName + "_" + time.Now().Format(r.TimeFormat)
	err := r.tx.Transaction(func(tx *gorm.DB) error {
		err := r.autoRetry(func() error {
			return tx.Migrator().RenameTable(r.tableName, newTableName)
		})
		if err != nil {
			return fmt.Errorf("修改表名失败 %s to %s :%s", r.tableName, newTableName, err.Error())
		}

		switch tx.Dialector.Name() {
		case config.DbTypePostgres: // 创建新表
			err = r.autoRetry(func() error {
				return tx.Debug().Exec("CREATE TABLE ? (LIKE ? INCLUDING ALL)", clause.Table{Name: r.tableName}, clause.Table{Name: newTableName}).Error
			})
			if err != nil {
				return fmt.Errorf("创建表失败 %s :%s", r.tableName, err.Error())
			}
			// 清理新表的序列字段的默认值，不清理在删表的时候会失败
			err = r.autoRetry(func() error {
				return userDb.ClearSequenceFieldDefaultValue(tx, newTableName, r.SeqFields)
			})
			if err != nil {
				return err
			}
			// 创建表后，需要将改表后的序列清除掉
		case config.DbTypeMysql:
			err = r.autoRetry(func() error {
				return tx.Debug().Exec("CREATE TABLE ? LIKE ?", clause.Table{Name: r.tableName}, clause.Table{Name: newTableName}).Error
			})
			if err != nil {
				return fmt.Errorf("创建表失败 %s :%s", r.tableName, err.Error())
			}
		}
		if r.splitCallback != nil {
			err = r.autoRetry(func() error {
				return r.splitCallback(&CallbackParams{Tx: tx, SrcTable: r.tableName, DstTable: newTableName})
			})
			ulogs.CheckErrf(err, "自动轮转表，回调失败旧表 %s 新表 %s", r.tableName, newTableName)
		}
		return nil
	})
	if err != nil {
		ulogs.Error("自动轮转表，修改表名失败", r.tableName, "新表名", newTableName, err)
	} else {
		ulogs.Log("自动轮转表", r.tableName, "修改表名成功", "新表名", newTableName)
	}
	// 如果最大保留数量为0，就不会清理表
	if r.MaxTableRetention <= 0 {
		return
	}
	// 查询以 this.tableName开头的表名
	tables, _err := userDb.FindTableWithPrefix(r.tx, r.tableName)
	if _err != nil {
		ulogs.Error("自动轮转表：%s", _err.Error())
		return
	}

	tableManager := retention.New(retention.Config{
		MaxRetain:  r.MaxTableRetention,
		Prefix:     r.tableName,
		Delimiter:  "_",
		TimeFormat: r.TimeFormat,
		Order:      false, // 按时间降序排序
		Criteria:   retention.ByTime,
	})
	tableManager.AddItems(tables)
	err = tableManager.Run(func(name string) error {
		return r.tx.Migrator().DropTable(name)
	})
	if err != nil {
		ulogs.Error("自动轮转表，删除表失败", err)
	}
}

func (r *TableRotate) autoRetry(f func() error) error {
	var err error
	for i := 0; i < r.Retry; i++ {
		err = f()
		if err == nil {
			return nil
		}
		if i < (r.Retry - 1) {
			time.Sleep(r.WaitTime)
		}
	}
	return fmt.Errorf("自动重试%d次后，还是失败 %v", r.Retry, err)
}

// retentionPeriodUnits 保留时长单位白名单（unit 会直接拼进 SQL，必须先校验）。
var retentionPeriodUnits = map[string]struct{}{
	"SECOND": {}, "MINUTE": {}, "HOUR": {}, "DAY": {}, "MONTH": {}, "YEAR": {},
}

// 回收表数据
func (r *TableRotate) runRotateTableData() {
	if r.DataRetentionPeriod <= 0 {
		return
	}
	var queryVal clause.Expr
	unit := strings.ToUpper(r.DataRetentionPeriodUnit)
	if _, ok := retentionPeriodUnits[unit]; !ok {
		ulogs.Error("自动轮转表，保留单位非法", r.tableName, r.DataRetentionPeriodUnit)
		return
	}
	retentionPeriod := r.DataRetentionPeriod // 用 int，不再 strconv.Itoa
	switch r.tx.Dialector.Name() {
	case config.DbTypeMysql:
		queryVal = clause.Expr{
			SQL:                "NOW() - INTERVAL ? " + unit,
			Vars:               []any{retentionPeriod},
			WithoutParentheses: false,
		}
	case config.DbTypePostgres:
		queryVal = clause.Expr{
			SQL:                "NOW() - (? * INTERVAL '1 " + unit + "')",
			Vars:               []any{retentionPeriod},
			WithoutParentheses: false,
		}
	}

	err := r.tx.Transaction(func(tx *gorm.DB) error {
		if err := tx.Table(r.tableName).Where(r.FilterField+" < ?", queryVal).Delete(nil).Error; err != nil {
			return err
		}
		if r.rotateCallback != nil {
			return r.rotateCallback(&CallbackParams{DstTable: r.tableName, SrcTable: r.tableName, Tx: tx})
		}
		return nil
	})

	if err != nil {
		switch _err := err.(type) {
		case *pgconn.PgError:
			if _err.Code == "42P01" {
				return
			}
		case *mysql.MySQLError:

		default:
			fmt.Println("fadsf", _err)
		}
		ulogs.Error("自动轮转表，回收表数据失败", r.tableName, "过滤字段", r.FilterField, "条件", retentionPeriod, unit, err)
	} else {
		ulogs.Log("自动轮转表", r.tableName, "回收表数据成功", "过滤字段", r.FilterField, "条件", retentionPeriod, unit)
	}

}
