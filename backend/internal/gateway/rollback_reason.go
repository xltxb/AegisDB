package gateway

import (
	"aegisdb/internal/apimsg"
	"aegisdb/pkg/sqlutil"
)

// dmlReason 把解析器"认不出"的原因换成走文案表的句子(#387):pkg/sqlutil 不依赖 apimsg,原因在那边只是中文。
// 每个格式串都要在这里有一条;rollback_reason_test.go 钉住解析器里的每一种原因都映射到了。
func dmlReason(u *sqlutil.ErrDMLUnsupported) error {
	switch u.Format {
	case "SET 里的列属于别的表:%s":
		return apimsg.Errorf("SET 里的列属于别的表:%s", u.Args...)
	case "SET 里的行构造写法":
		return apimsg.Errorf("SET 里的行构造写法")
	case "UPDATE 没有 SET":
		return apimsg.Errorf("UPDATE 没有 SET")
	case "UPDATE 没有改任何列":
		return apimsg.Errorf("UPDATE 没有改任何列")
	case "WHERE CURRENT OF 游标":
		return apimsg.Errorf("WHERE CURRENT OF 游标")
	case "WHERE 后面是空的":
		return apimsg.Errorf("WHERE 后面是空的")
	case "一次只能是一条语句":
		return apimsg.Errorf("一次只能是一条语句")
	case "不是 UPDATE / DELETE / INSERT":
		return apimsg.Errorf("不是 UPDATE / DELETE / INSERT")
	case "多表 DELETE":
		return apimsg.Errorf("多表 DELETE")
	case "多表写法":
		return apimsg.Errorf("多表写法")
	case "字符串的引号没有合上":
		return apimsg.Errorf("字符串的引号没有合上")
	case "字符串里有反斜杠,它是不是转义取决于服务器的 sql_mode":
		return apimsg.Errorf("字符串里有反斜杠,它是不是转义取决于服务器的 sql_mode")
	case "带 %s 的写法":
		return apimsg.Errorf("带 %s 的写法", u.Args...)
	case "带 %s 的多表写法":
		return apimsg.Errorf("带 %s 的多表写法", u.Args...)
	case "带 IGNORE 的写法":
		return apimsg.Errorf("带 IGNORE 的写法")
	case "带 RETURNING 的写法":
		return apimsg.Errorf("带 RETURNING 的写法")
	case "带 WITH 的语句":
		return apimsg.Errorf("带 WITH 的语句")
	case "标识符的引号没有合上":
		return apimsg.Errorf("标识符的引号没有合上")
	case "注释没有合上":
		return apimsg.Errorf("注释没有合上")
	case "块注释里套了块注释":
		return apimsg.Errorf("块注释里套了块注释")
	case "字符串里有反斜杠,它是不是转义取决于服务器的 standard_conforming_strings":
		return apimsg.Errorf("字符串里有反斜杠,它是不是转义取决于服务器的 standard_conforming_strings")
	case "空语句":
		return apimsg.Errorf("空语句")
	case "美元引号没有合上":
		return apimsg.Errorf("美元引号没有合上")
	case "表名层级太多:%s":
		return apimsg.Errorf("表名层级太多:%s", u.Args...)
	case "表后面带 %s":
		return apimsg.Errorf("表后面带 %s", u.Args...)
	case "认不出 INSERT 的列清单":
		return apimsg.Errorf("认不出 INSERT 的列清单")
	case "认不出 LIMIT":
		return apimsg.Errorf("认不出 LIMIT")
	case "认不出 ORDER BY":
		return apimsg.Errorf("认不出 ORDER BY")
	case "认不出 SET 的列":
		return apimsg.Errorf("认不出 SET 的列")
	case "认不出 VALUES":
		return apimsg.Errorf("认不出 VALUES")
	case "认不出 VALUES 之后的内容":
		return apimsg.Errorf("认不出 VALUES 之后的内容")
	case "认不出别名":
		return apimsg.Errorf("认不出别名")
	case "认不出的 DELETE":
		return apimsg.Errorf("认不出的 DELETE")
	case "认不出的 INSERT":
		return apimsg.Errorf("认不出的 INSERT")
	case "认不出表之后的内容":
		return apimsg.Errorf("认不出表之后的内容")
	case "认不出表名":
		return apimsg.Errorf("认不出表名")
	case "语句里有 MySQL 的可执行注释或优化器提示":
		return apimsg.Errorf("语句里有 MySQL 的可执行注释或优化器提示")
	}
	return apimsg.Errorf("%s", u.Reason)
}
