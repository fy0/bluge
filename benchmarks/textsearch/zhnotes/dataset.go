// Synthetic documents and relevance labels from XR bluge-seg-ablation.
package zhnotes

import "fmt"

type Doc struct {
	ID      string
	Title   string
	Content string
}

type Query struct {
	ID       string
	Category string
	Text     string
	Rel      map[string]int // docID -> graded relevance (2 = primary, 1 = secondary)
}

const (
	Cat1HardNeg = "C1_HardNeg_CharOverlap"
	Cat2Classic = "C2_Classic_Terms"
	Cat3Modern  = "C3_Modern_OOV"
	Cat4Short   = "C4_Short_Substr"
	Cat5Mixed   = "C5_Mixed_ZH_EN"
)

func BuildDataset() ([]Doc, []Query) {
	docs := []Doc{
		// ==================== C1: Hard Negatives & Target Pairs (Char Overlap + Bigram Boundary Traps) ====================
		{ID: "d001", Title: "人工智能推理系统架构综述", Content: "本文讨论人工智能在大规模推理调度中的算力分配、模型路由与延迟优化实践。"},
		{ID: "d002", Title: "工人智能家居改造与人工客服指南", Content: "工厂车间工人使用智能手机控制照明，同时引入人工客服处理售后智能手机咨询。"},
		{ID: "d003", Title: "智能穿戴与人工巡检协同方案", Content: "园区采用人工智能视觉识别辅助人工巡检，大幅降低人工误判率。"},

		{ID: "d004", Title: "关系型数据库事务隔离级别详解", Content: "深入解析数据库多版本并发控制、快照读、死锁检测以及崩溃恢复日志机制。"},
		{ID: "d005", Title: "仓储数据报表与立体仓库盘点", Content: "物流数据团队每日汇总出库单据，统计立体仓库各库区货物周转数据与库存盘点。"},
		{ID: "d006", Title: "分布式数据库分片路由设计", Content: "面向高吞吐业务的数据库水平拆分、一致性哈希与跨分片事务补偿机制。"},

		{ID: "d007", Title: "上海外滩历史建筑保护与更新", Content: "介绍上海外滩近代建筑群的结构修复、立面清洗以及上海城市记忆展览。"},
		{ID: "d008", Title: "水上活动海外推广策划案", Content: "面向暑期水上活动海外游客推出帆船冲浪体验，重点关注海上安全与海外营销渠道。"},
		{ID: "d009", Title: "上海轨道交通换乘枢纽分析", Content: "研究上海地铁早晚高峰客流疏导与换乘通道步行时间优化。"},

		{ID: "d010", Title: "科学计算中的稀疏矩阵求解", Content: "利用共轭梯度法与预处理技术在科学计算集群上高效求解大规模稀疏线性方程组。"},
		{ID: "d011", Title: "本科学生计算机实验课程大纲", Content: "面向计算机学院本科学生安排算法实验、编译原理课程设计与学期考核。"},
		{ID: "d012", Title: "高性能科学计算网格划分工具", Content: "对比有限元仿真中的自适应网格生成与并行科学计算加速效果。"},

		{ID: "d013", Title: "日本传统和服纹样与染色工艺", Content: "详述友禅染、西阵织等传统和服面料制作流程及四季穿着礼仪。"},
		{ID: "d014", Title: "中华人民共和国政务服务标准化", Content: "推进中华人民共和国政务服务窗口一网通办，强化便民服务评价与监督。"},

		{ID: "d015", Title: "程序静态分析与控制流图构建", Content: "通过抽象语法树与控制流图对大型程序进行空指针检查和死代码消除。"},
		{ID: "d016", Title: "审批流程顺序配置与表单编排", Content: "介绍企业内部请假流程顺序设置、并行会签节点与异常流转顺序规则。"},
		{ID: "d017", Title: "并发程序竞态条件排查手册", Content: "结合数据竞争检测器定位并发程序中的共享内存访问异常与锁顺序反转。"},

		{ID: "d018", Title: "北京大学图书馆古籍数字化工程", Content: "记录北京大学馆藏善本高清扫描、OCR 校对与开放阅览平台建设经验。"},
		{ID: "d019", Title: "北京大型活动大学生志愿服务", Content: "招募北京高校大学生参与大型国际会议引导、多语种翻译与现场后勤保障。"},

		{ID: "d020", Title: "网络安全攻防演练与入侵检测", Content: "构建覆盖流量审计、异常告警与自动化封禁的企业网络安全防护体系。"},
		{ID: "d021", Title: "全网营销活动与线路安全检查", Content: "保障双十一全网促销期间通信线路安全稳定，防止机房供电中断与网络拥塞。"},

		{ID: "d022", Title: "电子病历系统隐私脱敏规范", Content: "医院电子病历共享前需对患者姓名、身份证号与诊疗记录进行可逆脱敏处理。"},
		{ID: "d023", Title: "光电传感器病例记录与历史归档", Content: "整理光电设备故障记录与历史维护档案，建立备件更换周期预测表格。"},

		{ID: "d024", Title: "自动驾驶激光雷达点云融合", Content: "融合多线激光雷达点云与视觉特征，实现复杂城市道路的自动驾驶障碍物跟踪。"},
		{ID: "d025", Title: "自动售货机远程驱动与驾校预约", Content: "讲解自助售货机电机驱动控制板维修，以及驾校学员自动排队预约模拟驾驶体验。"},

		{ID: "d026", Title: "搜索引擎倒排索引压缩算法", Content: "对比变长字节编码、Frame-of-Reference 与 Roaring Bitmap 在搜索引擎中的压缩率。"},
		{ID: "d027", Title: "搜救犬体能训练与汽车引擎保养", Content: "消防搜救队记录日常搜救索引档案，同时维护特种救援车辆发动机引擎油路。"},

		{ID: "d028", Title: "内存泄漏定位与堆栈采样实战", Content: "通过定期采集堆内存快照与火焰图，定位长驻服务中的内存泄漏与对象滞留。"},
		{ID: "d029", Title: "室内装修防水防漏与存货清理", Content: "卫生间防渗漏施工验收要点，并核对仓库建材存货台账防止渗水损坏。"},

		// ==================== C2: Classic Chinese & Standard CS Terms (cjdict strength) ====================
		{ID: "d030", Title: "机器学习特征工程与模型评估", Content: "系统讲解机器学习中的特征缩放、交叉验证、过拟合正则化与偏差方差权衡。"},
		{ID: "d031", Title: "集成学习在工业机器学习中的落地", Content: "比较梯度提升树与随机森林在表格数据机器学习竞赛中的表现。"},
		{ID: "d032", Title: "工厂机器维护与员工技能学习", Content: "整理数控机器日常保养清单，组织新员工参加安全生产与机床操作学习班。"},

		{ID: "d033", Title: "深度神经网络梯度消失与残差连接", Content: "分析深层神经网络反向传播中的梯度消失现象，以及残差连接和归一化层的缓解机制。"},
		{ID: "d034", Title: "卷积神经网络轻量化剪枝技术", Content: "针对移动端推理场景介绍通道剪枝与量化感知训练对神经网络精度的影响。"},
		{ID: "d035", Title: "植物神经紊乱调理与社交网络影响", Content: "探讨长期熬夜引发神经衰弱的生活习惯，提醒减少睡前刷社交网络的频率。"},

		{ID: "d036", Title: "现代操作系统进程调度与虚拟内存", Content: "剖析操作系统时间片轮转、多级反馈队列、页表映射与缺页中断处理机制。"},
		{ID: "d037", Title: "实时操作系统中断延迟优化", Content: "降低嵌入式操作系统在工业控制场景下的中断响应抖动与优先级反转风险。"},
		{ID: "d038", Title: "操作指南与客服工单系统培训", Content: "规范新入职客服的日常操作手册与工单系统流转步骤，提升一次解决率。"},

		{ID: "d039", Title: "第三代半导体碳化硅器件工艺", Content: "综述碳化硅与氮化镓宽禁带半导体材料在高压快充与逆变器中的热管理优势。"},
		{ID: "d040", Title: "半导体光刻机极紫外光源进展", Content: "分析极紫外光刻系统反射镜镀膜与半导体晶圆良率控制技术。"},
		{ID: "d041", Title: "导体电阻测量与半成品检验标准", Content: "记录铜导线导体电阻实验步骤，并明确产线半成品抽检合格判定规则。"},

		{ID: "d042", Title: "自然语言处理中的词法与句法分析", Content: "回顾自然语言处理从统计隐马尔可夫模型到端到端预训练语言模型的演进路线。"},
		{ID: "d043", Title: "多语种自然语言处理评测基准", Content: "总结跨语言情感分类、命名实体识别与机器翻译等自然语言处理核心任务。"},
		{ID: "d044", Title: "大自然风光摄影与外语学习笔记", Content: "分享高原自然景观拍摄技巧，以及旅行途中处理外语沟通障碍的实用经验。"},

		{ID: "d045", Title: "全文搜索排序模型 BM25 原理", Content: "详解全文搜索中的词频饱和度、文档长度归一化与多字段加权召回策略。"},
		{ID: "d046", Title: "面向中文文档的全文搜索高亮实现", Content: "基于词项字节偏移在全文搜索结果中准确截断摘要并高亮匹配片段。"},
		{ID: "d047", Title: "论文全文排版规范与资料搜集", Content: "说明学位论文全文格式、参考文献编号要求，以及图书馆纸质资料搜寻方法。"},

		{ID: "d048", Title: "注意力机制与长上下文位置编码", Content: "剖析多头自注意力机制的二次复杂度瓶颈，对比旋转位置编码与滑动窗口注意力。"},
		{ID: "d049", Title: "线性注意力机制在流式推理中的优化", Content: "利用分块矩阵乘法降低注意力机制的显存占用并提升长文本吞吐。"},
		{ID: "d050", Title: "儿童注意力训练与家庭激励机制", Content: "家长可以通过番茄钟和阅读游戏帮助小学生提升专注注意力与养成良好习惯。"},

		{ID: "d051", Title: "新冠病毒变异株监测与疫苗研发", Content: "追踪新冠病毒刺突蛋白突变对中和抗体的影响，评估新一代多价疫苗保护效力。"},
		{ID: "d052", Title: "大规模核酸检测混采流程优化", Content: "总结十混一核酸检测样本转运、实验室扩增复核与阳性溯源调度方案。"},

		{ID: "d053", Title: "新能源汽车电池热管理系统设计", Content: "分析液冷板结构、相变材料与热泵空调在新能源汽车冬季续航中的协同作用。"},
		{ID: "d054", Title: "新能源汽车固态电池量产挑战", Content: "探讨硫化物电解质界面阻抗及新能源汽车高压平台快充安全性。"},
		{ID: "d055", Title: "新型清洁能源发电与传统汽车维修", Content: "介绍风电光伏新能源并网储能策略，附带燃油汽车保养常见故障排查。"},

		{ID: "d056", Title: "编译器中间表示与寄存器分配", Content: "讲解静态单赋值形式 SSA、活跃变量分析以及图着色和线性扫描寄存器分配算法。"},
		{ID: "d057", Title: "即时编译器热点探测与栈上替换", Content: "分析多层编译器如何通过调用计数与循环回边触发后台优化编译。"},

		{ID: "d058", Title: "分布式共识算法 Raft 工程实践", Content: "剖析领导者选举、日志复制、成员变更与快照压缩在强一致存储中的实现细节。"},
		{ID: "d059", Title: "密码学哈希函数与数字签名校验", Content: "对比 SHA-256、Ed25519 与国密 SM3 在软件包完整性校验与防篡改中的应用。"},

		// ==================== C3: Modern 2015-2026 OOV Terms (cjdict blind spots!) ====================
		{ID: "d060", Title: "大模型量化压缩与端侧部署实战", Content: "对比 INT4/FP8 权重量化对大模型生成质量的影响，以及在消费级显卡上的显存优化。"},
		{ID: "d061", Title: "企业级大模型微调与领域对齐", Content: "采用 LoRA 与偏好优化对开源大模型进行垂直行业指令微调与幻觉评测。"},
		{ID: "d062", Title: "大型建筑模型展览与雕塑模型制作", Content: "博物馆展出 1:50 大比例古建筑木构模型，介绍大型沙盘模型的灯光布展工艺。"},

		{ID: "d063", Title: "多智能体协同编排与工具调用架构", Content: "设计具备记忆管理、任务拆解与权限审批的自主智能体运行时与子代理通信协议。"},
		{ID: "d064", Title: "智能体上下文压缩与长期记忆检索", Content: "结合摘要归档与工作区文件挂载提升长周期智能体任务的执行稳定性。"},
		{ID: "d065", Title: "体育健身智能手环与体能监测报告", Content: "测评多款运动智能手表的心率、血氧与体脂估算精度，附带日常体能训练计划。"},

		{ID: "d066", Title: "插件系统沙箱隔离与权限清单设计", Content: "构建基于清单声明的插件系统，严格限制插件的域名白名单、工作区读写与内存上限。"},
		{ID: "d067", Title: "热重载插件系统生命周期管理", Content: "实现插件系统的动态加载、错误隔离、配置热更新与安全卸载机制。"},
		{ID: "d068", Title: "办公室插花艺术与邮件归档系统", Content: "工会周末插花活动通知：请把报名邮件发送至行政系统，注意不要遗漏附件。"},
		{ID: "d069", Title: "插画设计软件与零件管理系统", Content: "工业零件库存管理系统支持导出 BOM 清单，并附带平面插画排版素材库。"},

		{ID: "d070", Title: "微服务治理、熔断降级与链路追踪", Content: "探讨微服务架构下的服务发现、超时重试风暴治理以及分布式全链路可观测性。"},
		{ID: "d071", Title: "从单体架构平滑演进到微服务", Content: "按领域边界逐步拆分核心订单模块，避免微服务过早拆分带来的运维复杂度。"},
		{ID: "d072", Title: "微风露营地服务指南与细微隐患排查", Content: "景区客服中心提供细致入微的露营租赁服务，雨季注意检查帐篷防风绳。"},

		{ID: "d073", Title: "容器化部署与镜像分层构建优化", Content: "利用多阶段构建与只读根文件系统压缩容器化产物体积，缩短 CI 发布时间。"},
		{ID: "d074", Title: "有状态服务的容器化存储卷方案", Content: "评估本地持久化卷与分布式块存储在容器化数据库场景下的 IOPS 表现。"},
		{ID: "d075", Title: "玻璃容器化学清洗与自动化灌装", Content: "食品厂说明耐高温玻璃容器的碱液清洗化验标准，保障饮料灌装线卫生安全。"},

		{ID: "d076", Title: "开源软件许可证合规与供应链审计", Content: "解析 MIT、Apache-2.0 与 GPL 开源软件协议差异，建立依赖 SBOM 与漏洞告警流程。"},
		{ID: "d077", Title: "开源软件社区治理与维护者激励", Content: "总结高活跃度开源软件项目的 PR 评审规范、发布节奏与长期维护经验。"},
		{ID: "d078", Title: "开放办公区水源净化与软件采购", Content: "行政部已完成开放式办公区直饮水源滤芯更换，并启动年度正版办公软件采购。"},

		{ID: "d079", Title: "微信小程序分包加载与首屏优化", Content: "通过分包预下载、骨架屏与本地缓存减少微信小程序冷启动白屏耗时。"},
		{ID: "d080", Title: "微信小程序支付回调与安全验签", Content: "实现微信小程序统一下单、异步通知幂等处理与证书自动轮换。"},
		{ID: "d081", Title: "微弱信号放大器与小学程序启蒙", Content: "物理课讲解微弱电信号滤波实验，信息技术课带小学生体验图形化编程程序。"},

		{ID: "d082", Title: "二维码纠错等级与动态防伪生成", Content: "详解 Reed-Solomon 纠错码在二维码受损识别中的作用，及动态时效二维码防截屏方案。"},
		{ID: "d083", Title: "高并发二维码扫码核销架构", Content: "应对演唱会瞬时扫码高峰的二维码状态机设计与离线容灾校验。"},
		{ID: "d084", Title: "二维几何投影与编码规范修订", Content: "图形学笔记总结二维坐标系变换矩阵，以及团队统一字符编码格式规范。"},

		{ID: "d085", Title: "国产芯片封装测试与算力加速卡", Content: "分析先进封装 Chiplet 互联带宽对 AI 推理芯片能效比和成本结构的影响。"},
		{ID: "d086", Title: "低功耗物联网芯片安全启动机制", Content: "在资源受限的边缘芯片上实现硬件信任根、安全引导与固件签名校验。"},
		{ID: "d087", Title: "灯芯草编织工艺与木片雕刻展", Content: "非遗展厅呈现江南灯芯草席编织技艺，同期展出传统木片浮雕手工艺品。"},

		{ID: "d088", Title: "提示词工程与结构化输出约束", Content: "通过少样本示例、思维链与 JSON Schema 约束提高大模型提示词的指令遵循稳定性。"},
		{ID: "d089", Title: "防提示词注入攻击的沙箱边界", Content: "隔离不可信外部文档与系统提示词，防止间接提示词注入劫持工具调用。"},
		{ID: "d090", Title: "会议温馨提示与演讲稿词汇润色", Content: "会务组发布参会交通提示，建议演讲嘉宾精简专业名词提升现场互动体验。"},

		{ID: "d091", Title: "向量检索 HNSW 与混合排序架构", Content: "将稠密向量检索与 BM25 词法召回通过 RRF 倒数排名融合，兼顾语义泛化与精确匹配。"},
		{ID: "d092", Title: "量化压缩降低向量检索内存占用", Content: "对比标量量化 SQ8 与乘积量化在百万级向量检索中的召回率与延迟折中。"},
		{ID: "d093", Title: "二维向量运算与档案室目录检阅", Content: "高中数学复习平面向量点积公式，学校档案室更新纸质索引目录供师生查阅。"},

		{ID: "d094", Title: "企业知识库文档切分与增量索引", Content: "针对 Markdown、PDF 与代码库构建语义分块流水线，实现企业知识库秒级增量更新。"},
		{ID: "d095", Title: "个人知识库双链笔记与全文检索", Content: "梳理个人知识库标签体系、附件索引与跨会话知识沉淀工作流。"},
		{ID: "d096", Title: "历史知识竞赛与冷库温湿度监控", Content: "校园举办世界历史知识问答赛，后勤同步巡检食堂冷库温湿度记录仪。"},

		{ID: "d097", Title: "直播带货高并发秒杀与库存扣减", Content: "应对直播带货瞬间流量洪峰的 Redis 预扣库存、异步落库与防超卖架构。"},
		{ID: "d098", Title: "区块链智能合约安全审计清单", Content: "排查区块链合约中的重入攻击、整数溢出与权限校验缺陷。"},
		{ID: "d099", Title: "元宇宙空间渲染与低延迟音视频", Content: "探索元宇宙多人虚拟会场的 WebRTC 空间音频与实时骨骼同步协议。"},

		// ==================== C4: Short / 1-Char / Subword Targets ====================
		{ID: "d100", Title: "Go 并发读写锁与无锁队列性能对比", Content: "实测高竞争场景下互斥锁、读写锁与原子 CAS 无锁队列的吞吐与尾延迟。"},
		{ID: "d101", Title: "分布式锁续期与时钟漂移风险", Content: "分析基于租约的分布式锁在 GC 停顿与网络分区下的脑裂隐患与 Fencing Token 方案。"},
		{ID: "d102", Title: "协程栈动态扩缩容与逃逸分析", Content: "解析 Go 运行时连续栈增长拷贝、指针调整以及编译器逃逸分析对堆分配的影响。"},
		{ID: "d103", Title: "调用栈深度限制防止脚本递归溢出", Content: "在嵌入式脚本引擎中设置调用栈槽位上限，防止恶意无限递归击穿宿主进程栈。"},
		{ID: "d104", Title: "B+ 树索引页分裂与范围扫描", Content: "图解数据库 B+ 树节点填充因子、页分裂合并以及顺序范围查询的局部性优势。"},
		{ID: "d105", Title: "前向后缀树与前缀字典树压缩", Content: "比较双数组前缀树与基数树在路由匹配与词典检索中的内存效率。"},
		{ID: "d106", Title: "多核 CPU 缓存一致性协议 MESI", Content: "详解多核处理器缓存行伪共享、内存屏障与原子指令对并发吞吐的影响。"},
		{ID: "d107", Title: "操作系统内核态与用户态切换开销", Content: "测量系统调用陷入内核上下文切换成本以及 io_uring 批处理带来的收益。"},
		{ID: "d108", Title: "多级缓存穿透、击穿与雪崩治理", Content: "利用本地内存缓存、布隆过滤器与 Singleflight 合并回源保护后端存储。"},
		{ID: "d109", Title: "浏览器与 CDN 缓存失效策略", Content: "合理配置 Cache-Control、ETag 与版本号哈希实现静态资源强缓存与瞬时更新。"},
		{ID: "d110", Title: "中文分词算法对比：规则、词典与统计", Content: "对比最大正向匹配分词、双字切分与神经网络分词在搜索召回率上的差异。"},
		{ID: "d111", Title: "高并发连接池设计与背压控制", Content: "通过有界队列、信号量限流与连接复用防止高并发流量打垮下游依赖。"},

		// ==================== C5: Mixed ZH+EN Technical Docs (XR-realistic) ====================
		{ID: "d112", Title: "go-quickjs 沙箱隔离与 AsyncContext 实践", Content: "利用 go-quickjs 的 AsyncContext 在跨 await 异步调用中严格绑定单次插件调用权与内存上限。"},
		{ID: "d113", Title: "go-quickjs 运行时池化与原型链防污染", Content: "分析 go-quickjs 复用 Runtime 时冻结 Object.prototype 与隔离全局变量的工程细节。"},
		{ID: "d114", Title: "moejs 沙箱配置与对象懒加载测试", Content: "记录 moejs 在高并发短命沙箱下的堆内存占用与 Go map 延迟转换基准。"},

		{ID: "d115", Title: "Bluge 倒排索引与混合向量检索改造", Content: "基于 fy0/bluge 构建磁盘全文倒排索引，并结合 Flat/USearch 向量后端实现混合检索。"},
		{ID: "d116", Title: "Bluge 索引写入批量提交与段合并调优", Content: "通过 UpdateMany 批写入减少 Bluge 小段碎片并降低搜索查询延迟。"},
		{ID: "d117", Title: "Elasticsearch 倒排索引分片与副本策略", Content: "介绍 Elasticsearch 集群中的倒排索引刷新间隔与冷热数据分层。"},

		{ID: "d118", Title: "WASI 文件权限沙箱与 os.Root 目录挂载", Content: "解析 WASI preview 1 的默认拒绝能力模型，利用 Go os.Root 防止路径穿越和符号链接逃逸。"},
		{ID: "d119", Title: "WASI 时钟、随机源与无 Socket 隔离", Content: "说明在 WASI 沙箱中显式注入只读目录、虚拟时钟和受控标准输出的安全规范。"},
		{ID: "d120", Title: "Linux 文件权限 chmod 与 ACL 配置", Content: "讲解 POSIX 文件权限位、粘滞位与多用户目录访问控制列表设置。"},

		{ID: "d121", Title: "TypeScript 语法剥离 tsstrip.wasm 集成", Content: "内嵌零导入的 swc_ts_fast_strip Wasm 模块，透明完成 TypeScript 类型擦除并保持行号 1:1 对齐。"},
		{ID: "d122", Title: "TypeScript 编译配置 tsconfig 严格模式", Content: "开启 strictNullChecks 与 noImplicitAny 提升大型前端 TypeScript 工程代码质量。"},

		{ID: "d123", Title: "SQLite WAL 并发读写与 busy_timeout 调优", Content: "开启 SQLite WAL 日志模式支持多读单写并发，合理配置 busy_timeout 避免 SQLITE_BUSY 错误。"},
		{ID: "d124", Title: "SQLite 纯 Go 驱动 ncruces/go-sqlite3 选型", Content: "对比 ncruces/go-sqlite3 的 Wasm 方案与 wasm2go 纯 Go 转译版本的性能与体积。"},
		{ID: "d125", Title: "PostgreSQL WAL 归档与逻辑复制", Content: "配置 PostgreSQL WAL 预写日志归档实现时间点恢复与异地容灾。"},

		{ID: "d126", Title: "HTTP SSRF 防护与私有 CIDR 拨号拦截", Content: "在 net.Dialer 层通过 netguard 拦截内网回环地址、私有网段与云元数据 169.254.169.254，防止 HTTP SSRF 攻击。"},
		{ID: "d127", Title: "HTTP 反向代理超时与连接池配置", Content: "合理设置 HTTP Transport 的 IdleConnTimeout 与 ResponseHeaderTimeout 防止慢速连接耗尽句柄。"},

		{ID: "d128", Title: "React 渲染性能分析与 Hooks 记忆化", Content: "使用 Profiler 定位 React 组件无效重渲染，结合 useMemo、useCallback 与虚拟列表优化长列表。"},
		{ID: "d129", Title: "Vue 3 响应式依赖追踪与列表渲染优化", Content: "分析 Vue 3 Proxy 依赖收集机制及 v-memo 在大表格渲染中的性能收益。"},

		{ID: "d130", Title: "Docker 容器镜像多阶段构建与安全扫描", Content: "使用 distroless 基础镜像裁剪 Docker 容器镜像体积，在 CI 中集成 Trivy 漏洞扫描。"},
		{ID: "d131", Title: "Docker Compose 本地开发多服务编排", Content: "通过 Docker Compose 一键拉起应用、数据库与对象存储模拟环境。"},

		{ID: "d132", Title: "OAuth2 令牌刷新与 PKCE 授权码流程", Content: "实现 OAuth2 短期访问令牌、刷新令牌轮换与单次使用重放检测机制。"},
		{ID: "d133", Title: "JWT 签名密钥轮换与吊销列表设计", Content: "结合 JWKS 端点与短期过期策略安全管理 JWT 身份凭证。"},

		{ID: "d134", Title: "WebAssembly 内存上限与线形内存零拷贝", Content: "配置 WebAssembly 线性内存页上限防止 OOM，通过 ArrayBuffer 视图在 JS 与 Wasm 间零拷贝读写。"},
		{ID: "d135", Title: "WebAssembly ESM 原生 import 规范实践", Content: "使用 import { add } from './m.wasm' 与 import source 语法实现静态与源码阶段模块加载。"},

		{ID: "d136", Title: "gRPC 流式超时控制与 Keepalive 保活", Content: "配置 gRPC 双向流式 RPC 的上下文截止时间、心跳探测与重试退避策略。"},
		{ID: "d137", Title: "Prometheus 指标采集、直方图与告警规则", Content: "规范 Prometheus Counter、Gauge 与 Histogram 埋点命名，避免高基数标签撑爆时序库。"},
	}

	// Add ~70 realistic topical background/noise documents so corpus reaches ~207 docs with realistic IDF!
	bgTopics := [][2]string{
		{"Kubernetes Pod 探针配置指南", "合理设置 livenessProbe、readinessProbe 与 startupProbe 避免滚动升级期间请求失败。"},
		{"Redis 持久化 RDB 与 AOF 混合模式", "分析 Redis RDB 快照叉进程写时复制开销与 AOF 重写期间磁盘 IO 抖动。"},
		{"Kafka 分区重平衡与消费幂等", "使用协作增量重平衡协议缩短 Kafka 消费停顿，并基于业务唯一键保证下游幂等写入。"},
		{"Nginx 限流令牌桶与反向代理调优", "配置 limit_req_zone 抵御突发 CC 流量，开启 keepalive 减少上游 TCP 握手开销。"},
		{"Linux epoll 边缘触发与水平触发", "详解非阻塞套接字配合 epoll 边缘触发循环读写直至 EAGAIN 的正确写法。"},
		{"TCP 拥塞控制 BBR 算法解析", "基于带宽与最小往返延迟估计调整发送速率，显著改善高丢包跨国链路吞吐。"},
		{"TLS 1.3 握手优化与零往返恢复", "分析 TLS 1.3 减少一次 RTT 握手的密码学变更及 0-RTT 重放攻击防御边界。"},
		{"DNS 缓存投毒与 DoH 加密解析", "部署 DNSSEC 校验与 DNS over HTTPS 防止中间人劫持域名解析结果。"},
		{"Git 变基与二分查找定位回归", "使用 git bisect 自动化脚本在数百个提交中快速锁定引入性能退化的变更点。"},
		{"Go 垃圾回收三色标记与混合写屏障", "理解 Go GC 并发标记、辅助标记开销以及 GOGC 与 GOMEMLIMIT 协同调优。"},
		{"Go context 取消传播与 goroutine 泄漏排查", "遵循 context 作为首参传递原则，结合 goleak 单元测试防范后台协程泄漏。"},
		{"Rust 所有权借用检查与零成本抽象", "对比引用计数 Rc/Arc 与编译期生命周期标注在无 GC 系统编程中的内存安全保证。"},
		{"Python 异步事件循环 asyncio 踩坑记录", "避免在协程中直接调用阻塞式网络或文件库，必要时通过线程池执行器隔离。"},
		{"C++ 智能指针与移动语义最佳实践", "优先使用 unique_ptr 表达独占所有权，谨慎处理 shared_ptr 循环引用导致的内存滞留。"},
		{"MySQL InnoDB 聚簇索引与回表优化", "利用覆盖索引减少二级索引查询回表次数，注意最左前缀匹配原则。"},
		{"ClickHouse 列式存储与稀疏主键索引", "通过合理的排序键与分区粒度加速海量日志聚合分析查询。"},
		{"对象存储 S3 分片上传与预签名链接", "大文件直传对象存储时使用分片断点续传，并通过短期预签名 URL 避免暴露长期密钥。"},
		{"CDN 边缘计算与动态路由加速", "利用边缘节点就近终止 TLS 并执行轻量鉴权脚本，降低源站带宽压力。"},
		{"GraphQL 批量加载 DataLoader 防 N+1", "在解析嵌套关联字段时合并同一事件循环内的数据库查询，解决典型 N+1 性能问题。"},
		{"WebSocket 心跳保活与断线重连退避", "前端使用指数退避加随机抖动重连 WebSocket，服务端及时清理半开僵死连接。"},
		{"OpenTelemetry 分布式追踪采样策略", "结合头部采样与尾部错误采样，在控制存储成本的同时保留全部慢请求与异常链路。"},
		{"日志结构化采集与敏感字段脱敏", "使用 zap 输出 JSON 结构化日志，在落盘前自动掩码令牌、密码与手机号。"},
		{"CI/CD 蓝绿发布与金丝雀灰度切流", "按百分比逐步放量验证错误率与延迟指标，异常时秒级回滚至稳定版本。"},
		{"单元测试表格驱动与依赖注入设计", "通过窄接口抽象外部存储与时钟，编写确定性高、运行快的 Go 表格驱动单元测试。"},
		{"混沌工程故障注入与容灾演练", "在预发环境模拟磁盘写满、依赖超时与节点宕机，验证自动降级预案是否生效。"},
		{"软件架构演进中的领域驱动设计", "划分限界上下文与聚合根边界，用通用语言拉齐研发与业务团队对核心规则的理解。"},
		{"设计模式实战：责任链与装饰器", "在 HTTP 中间件和任务流水线中灵活组合鉴权、限流、审计与重试装饰器。"},
		{"编码字符集 UTF-8 与 UTF-16 转换细节", "注意代理对字符在 JavaScript 字符串 length 与 Go rune 计数上的差异，防止截断乱码。"},
		{"正则表达式灾难性回溯 ReDoS 防护", "剖析回溯引擎遇到嵌套量词时的指数耗时，优先采用线性时间引擎或设置超时中断。"},
		{"时区处理 IANA 数据库与夏令时陷阱", "服务端统一存储 UTC 时间戳，前端按 IANA 时区标识符渲染本地时间，避免硬编码偏移。"},
		{"国际化翻译文案管理与复数规则", "结合 CLDR 复数规则与占位符模板支持多语言界面，避免直接拼接词序导致语法错误。"},
		{"无障碍网页设计 ARIA 与键盘导航", "为弹窗、下拉菜单和表单错误提示补充语义角色与焦点管理，提升键盘与读屏体验。"},
		{"CSS 网格布局与暗黑主题变量设计", "利用 CSS 自定义属性统一管理亮暗色令牌，避免硬编码颜色导致对比度失效。"},
		{"前端打包体积分析与 Tree Shaking", "借助产物可视化图谱定位冗余依赖，使用 ESM 命名导出和按需动态导入压低首屏包大小。"},
		{"移动端弱网体验优化与离线队列", "对表单提交与状态更新实现本地乐观更新与持久化重试队列，平滑应对地铁电梯断网。"},
		{"跨平台桌面应用窗口生命周期管理", "处理最小化托盘驻留、系统休眠唤醒回调与单实例锁防多开冲突。"},
		{"Windows 系统服务安装与最小权限降权", "为后台守护进程配置专用服务账户与目录最小读写权限，避免以最高系统权限常驻。"},
		{"macOS 应用公证与代码签名流水线", "自动化配置开发者证书、Hardened Runtime 权限清单与苹果公证票据装订。"},
		{"Linux systemd 单元配置与平滑重启", "配置 Restart=on-failure、内存上限与优雅停机等待时长，避免强制击杀进行中的任务。"},
		{"密码存储 Argon2id 参数选型指南", "根据服务器硬件配置内存硬度和迭代次数，拒绝使用无盐 MD5 或 SHA1 存储口令。"},
		{"CSRF 防护同源策略与 SameSite Cookie", "对状态变更接口结合 SameSite=Lax、Origin 校验与反跨站令牌多重防线。"},
		{"SQL 注入防御与参数化预编译语句", "严禁字符串拼接用户输入构造 SQL，动态排序字段必须经过严格白名单映射。"},
		{"文件上传安全：魔数校验与隔离存储", "校验文件头魔数、剥离图片 EXIF 信息并禁止上传目录具备脚本执行权限。"},
		{"密钥管理系统轮换与最小暴露面", "将第三方 API 密钥集中托管并按插件与域名白名单动态注入，杜绝明文落库或写进代码仓。"},
		{"数据备份 3-2-1 策略与定期恢复演练", "保留多副本异地加密备份，并每月自动执行恢复校验确保备份文件真实可用。"},
		{"财务报销审批制度与发票查验流程", "员工出差需在返程十五日内提交电子发票与行程单，财务核验税号后统一打款。"},
		{"项目管理敏捷迭代与站会沟通技巧", "控制每日站会在十五分钟内聚焦阻塞项，迭代评审会围绕可交付增量收集反馈。"},
		{"技术文档写作：架构决策记录 ADR", "记录关键技术选型的背景、备选方案、权衡依据与后续影响，降低团队历史包袱。"},
		{"咖啡烘焙曲线与手冲萃取水温控制", "浅烘埃塞俄比亚豆建议九十二度水温分段注水，突出花香与明亮柑橘酸质。"},
		{"家庭阳台绿植养护与土壤透气配比", "多肉与观叶植物需按季节控制浇水频次，混入珍珠岩和赤玉土改善盆土排水。"},
		{"马拉松赛前八周体能分配与补给策略", "循序渐进提升长距离有氧跑量，赛前一周减量蓄能并规划每五公里电解质补给。"},
		{"川菜家常菜谱：麻婆豆腐与水煮肉片", "选用郫县豆瓣酱小火炒出红油，豆腐焯淡盐水去豆腥且不易碎，出锅撒花椒面提香。"},
		{"秋季徒步装备清单与失温预防常识", "坚持排汗层、保暖层与防风防水壳三层穿衣法，随身携带急救保温毯与高热量口粮。"},
		{"古典音乐入门：巴赫平均律与协奏曲", "从复调织体聆听声部对话，感受巴洛克时期严谨对称的结构美学。"},
		{"胶片摄影测光技巧与暗房冲洗步骤", "负片曝光宁过勿欠以保留暗部细节，严格控制显影液温度与搅动节奏获得细腻颗粒。"},
		{"天文观测指南：双筒望远镜与星图应用", "选择光污染较低的晴朗新月夜，从猎户座大星云和仙女座星系开始熟悉深空天体。"},
		{"宋代瓷器五大名窑鉴赏要点", "对比汝窑天青釉开片、官窑紫口铁足与定窑白瓷刻花工艺特征。"},
		{"现代心理学：认知偏差与决策复盘", "识别确认偏误、沉没成本效应与幸存者偏差，通过事前验尸法提高关键决策质量。"},
		{"城市公共交通慢行系统规划思考", "打通非机动车道断点与遮阴廊道，让自行车与步行成为三公里内高效舒适的出行选择。"},
		{"睡眠卫生习惯与昼夜节律调节", "固定起床时间、上午充分接触自然光照并避免午后摄入过量咖啡因有助改善深睡比例。"},
		{"个人理财基础：应急备用金与资产配置", "先留足六个月生活费作为高流动性储备，再按风险承受能力分散配置债券与宽基指数。"},
		{"高效阅读方法：主题阅读与费曼输出", "围绕一个具体问题横向对照三本经典著作，并用自己的语言写下可执行总结检验理解。"},
		{"办公人体工学座椅与显示器高度调节", "屏幕顶边略低于视线水平线，保持肘部九十度支撑以减轻久坐肩颈疲劳。"},
		{"声音声学基础：房间吸音与麦克风摆位", "减少硬质平行墙面驻波反射，心形指向动圈麦靠近声源可显著降低环境底噪。"},
		{"电子书排版规范与字体渲染优化", "中英文混排合理留白并选用清晰度高的黑体与等宽代码字体，改善长文阅读舒适度。"},
		{"旅行签证材料准备与行程单核对", "提前确认护照有效期超过六个月，准备在职证明、银行流水与可免费取消的酒店预订单。"},
		{"急救常识：海姆立克急救法与心肺复苏", "掌握成人与婴幼儿异物卡喉施救姿势差异，黄金四分钟内及时呼救并规范胸外按压。"},
		{"图书分类法与家庭书架整理技巧", "按学科大类与阅读频次分区摆放，定期清理闲置书籍保持书房整洁通透。"},
		{"海洋生态系统珊瑚礁白化原因综述", "持续海水升温导致共生虫黄藻流失，威胁热带海洋生物多样性与渔业资源。"},
		{"气象学基础：锋面降雨与台风路径预报", "利用数值天气预报集合模式与卫星云图综合研判台风登陆时间与强风圈范围。"},
	}

	for i, bg := range bgTopics {
		docs = append(docs, Doc{
			ID:      fmt.Sprintf("bg%03d", i+1),
			Title:   bg[0],
			Content: bg[1],
		})
	}

	// ==================== 60 Stratified Graded Queries (12 per category) ====================
	queries := []Query{
		// C1: Hard Negatives (Char Overlap & Bigram Boundary Traps)
		{ID: "q01", Category: Cat1HardNeg, Text: "人工智能", Rel: map[string]int{"d001": 2, "d003": 1}},
		{ID: "q02", Category: Cat1HardNeg, Text: "数据库", Rel: map[string]int{"d004": 2, "d006": 2}},
		{ID: "q03", Category: Cat1HardNeg, Text: "上海", Rel: map[string]int{"d007": 2, "d009": 2}},
		{ID: "q04", Category: Cat1HardNeg, Text: "科学计算", Rel: map[string]int{"d010": 2, "d012": 2}},
		{ID: "q05", Category: Cat1HardNeg, Text: "和服", Rel: map[string]int{"d013": 2}},
		{ID: "q06", Category: Cat1HardNeg, Text: "程序分析", Rel: map[string]int{"d015": 2, "d017": 1}},
		{ID: "q07", Category: Cat1HardNeg, Text: "北京大学", Rel: map[string]int{"d018": 2}},
		{ID: "q08", Category: Cat1HardNeg, Text: "网络安全", Rel: map[string]int{"d020": 2}},
		{ID: "q09", Category: Cat1HardNeg, Text: "电子病历", Rel: map[string]int{"d022": 2}},
		{ID: "q10", Category: Cat1HardNeg, Text: "自动驾驶", Rel: map[string]int{"d024": 2}},
		{ID: "q11", Category: Cat1HardNeg, Text: "搜索引擎", Rel: map[string]int{"d026": 2}},
		{ID: "q12", Category: Cat1HardNeg, Text: "内存泄漏", Rel: map[string]int{"d028": 2}},

		// C2: Classic Chinese & Standard CS Terms (cjdict strength)
		{ID: "q13", Category: Cat2Classic, Text: "机器学习", Rel: map[string]int{"d030": 2, "d031": 2}},
		{ID: "q14", Category: Cat2Classic, Text: "神经网络", Rel: map[string]int{"d033": 2, "d034": 2}},
		{ID: "q15", Category: Cat2Classic, Text: "操作系统", Rel: map[string]int{"d036": 2, "d037": 2}},
		{ID: "q16", Category: Cat2Classic, Text: "半导体工艺", Rel: map[string]int{"d039": 2, "d040": 1}},
		{ID: "q17", Category: Cat2Classic, Text: "自然语言处理", Rel: map[string]int{"d042": 2, "d043": 2}},
		{ID: "q18", Category: Cat2Classic, Text: "全文搜索", Rel: map[string]int{"d045": 2, "d046": 2}},
		{ID: "q19", Category: Cat2Classic, Text: "注意力机制", Rel: map[string]int{"d048": 2, "d049": 2}},
		{ID: "q20", Category: Cat2Classic, Text: "新冠疫苗", Rel: map[string]int{"d051": 2}},
		{ID: "q21", Category: Cat2Classic, Text: "核酸检测", Rel: map[string]int{"d052": 2}},
		{ID: "q22", Category: Cat2Classic, Text: "新能源汽车", Rel: map[string]int{"d053": 2, "d054": 2}},
		{ID: "q23", Category: Cat2Classic, Text: "编译器寄存器分配", Rel: map[string]int{"d056": 2, "d057": 1}},
		{ID: "q24", Category: Cat2Classic, Text: "密码学数字签名", Rel: map[string]int{"d059": 2}},

		// C3: Modern 2015-2026 OOV Terms (cjdict blind spots)
		{ID: "q25", Category: Cat3Modern, Text: "大模型量化", Rel: map[string]int{"d060": 2, "d061": 1}},
		{ID: "q26", Category: Cat3Modern, Text: "智能体编排", Rel: map[string]int{"d063": 2, "d064": 1}},
		{ID: "q27", Category: Cat3Modern, Text: "插件系统", Rel: map[string]int{"d066": 2, "d067": 2}},
		{ID: "q28", Category: Cat3Modern, Text: "微服务架构", Rel: map[string]int{"d070": 2, "d071": 2}},
		{ID: "q29", Category: Cat3Modern, Text: "容器化部署", Rel: map[string]int{"d073": 2, "d074": 1}},
		{ID: "q30", Category: Cat3Modern, Text: "开源软件", Rel: map[string]int{"d076": 2, "d077": 2}},
		{ID: "q31", Category: Cat3Modern, Text: "微信小程序", Rel: map[string]int{"d079": 2, "d080": 2}},
		{ID: "q32", Category: Cat3Modern, Text: "二维码防伪", Rel: map[string]int{"d082": 2, "d083": 1}},
		{ID: "q33", Category: Cat3Modern, Text: "芯片安全启动", Rel: map[string]int{"d086": 2, "d085": 1}},
		{ID: "q34", Category: Cat3Modern, Text: "提示词注入", Rel: map[string]int{"d089": 2, "d088": 1}},
		{ID: "q35", Category: Cat3Modern, Text: "向量检索", Rel: map[string]int{"d091": 2, "d092": 2}},
		{ID: "q36", Category: Cat3Modern, Text: "知识库增量索引", Rel: map[string]int{"d094": 2, "d095": 1}},

		// C4: Short / 1-Char / Subword Queries
		{ID: "q37", Category: Cat4Short, Text: "锁", Rel: map[string]int{"d100": 2, "d101": 2, "d017": 1}},
		{ID: "q38", Category: Cat4Short, Text: "栈", Rel: map[string]int{"d102": 2, "d103": 2, "d028": 1}},
		{ID: "q39", Category: Cat4Short, Text: "树", Rel: map[string]int{"d104": 2, "d105": 2, "d031": 1}},
		{ID: "q40", Category: Cat4Short, Text: "核", Rel: map[string]int{"d106": 2, "d107": 2}},
		{ID: "q41", Category: Cat4Short, Text: "插件", Rel: map[string]int{"d066": 2, "d067": 2}},
		{ID: "q42", Category: Cat4Short, Text: "芯片", Rel: map[string]int{"d085": 2, "d086": 2}},
		{ID: "q43", Category: Cat4Short, Text: "微信", Rel: map[string]int{"d079": 2, "d080": 2}},
		{ID: "q44", Category: Cat4Short, Text: "缓存", Rel: map[string]int{"d108": 2, "d109": 2, "d106": 1}},
		{ID: "q45", Category: Cat4Short, Text: "分词", Rel: map[string]int{"d110": 2}},
		{ID: "q46", Category: Cat4Short, Text: "并发", Rel: map[string]int{"d111": 2, "d100": 1, "d017": 1, "d123": 1}},
		{ID: "q47", Category: Cat4Short, Text: "容器", Rel: map[string]int{"d073": 2, "d074": 2, "d130": 1}},
		{ID: "q48", Category: Cat4Short, Text: "直播", Rel: map[string]int{"d097": 2}},

		// C5: Mixed ZH+EN Technical Queries (XR-realistic)
		{ID: "q49", Category: Cat5Mixed, Text: "go-quickjs 沙箱", Rel: map[string]int{"d112": 2, "d113": 1}},
		{ID: "q50", Category: Cat5Mixed, Text: "Bluge 倒排索引", Rel: map[string]int{"d115": 2, "d116": 1}},
		{ID: "q51", Category: Cat5Mixed, Text: "WASI 文件权限", Rel: map[string]int{"d118": 2, "d119": 1}},
		{ID: "q52", Category: Cat5Mixed, Text: "TypeScript 语法剥离", Rel: map[string]int{"d121": 2}},
		{ID: "q53", Category: Cat5Mixed, Text: "SQLite WAL 并发", Rel: map[string]int{"d123": 2, "d124": 1}},
		{ID: "q54", Category: Cat5Mixed, Text: "HTTP SSRF 防护", Rel: map[string]int{"d126": 2}},
		{ID: "q55", Category: Cat5Mixed, Text: "React 渲染性能", Rel: map[string]int{"d128": 2}},
		{ID: "q56", Category: Cat5Mixed, Text: "Docker 容器镜像", Rel: map[string]int{"d130": 2, "d131": 1}},
		{ID: "q57", Category: Cat5Mixed, Text: "OAuth2 令牌刷新", Rel: map[string]int{"d132": 2}},
		{ID: "q58", Category: Cat5Mixed, Text: "WebAssembly 内存上限", Rel: map[string]int{"d134": 2, "d135": 1}},
		{ID: "q59", Category: Cat5Mixed, Text: "gRPC 流式超时", Rel: map[string]int{"d136": 2}},
		{ID: "q60", Category: Cat5Mixed, Text: "Prometheus 指标采集", Rel: map[string]int{"d137": 2}},
	}

	return docs, queries
}
