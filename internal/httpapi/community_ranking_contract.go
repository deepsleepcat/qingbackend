package httpapi

import (
 "time"
 "github.com/gin-gonic/gin"
)

func communityRankingData(c *gin.Context, items any, total int64, page,pageSize int,kind string) gin.H {
 now:=time.Now().UTC()
 rangeName:=c.DefaultQuery("range","all")
 start,_:=communityTimeRangeStart(rangeName,now)
 var window any
 if start>0 { window=gin.H{"start":time.Unix(start,0).UTC().Format(time.RFC3339),"end":time.Unix(now.Unix(),0).UTC().Format(time.RFC3339),"timezone":"UTC"} }
 metric:="likes"
 reason:="按当前仍有效点赞事件的时间统计；取消点赞不计入当前榜单"
 coverage:="complete"
 if kind==communityRankingMods {
  metric="downloads"
  if start>0 { coverage="partial";reason="仅覆盖开始记录下载事件后的真实下载；此前累计下载缺少事件时间，未分摊到时间窗口" } else {reason="真实累计附件下载；仅包含明确的rwmod模组附件"}
 }
 return gin.H{"items":items,"total":total,"page":page,"page_size":pageSize,"type":kind,"range":rangeName,"window":window,"metric":metric,"coverage":coverage,"reason":reason}
}
