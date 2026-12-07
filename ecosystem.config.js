module.exports = {
  apps: [
    // API 服务器
    {
      // 名字必须与 manage.sh health 里的 `pm2 restart free-proxy-hunter-api-server`
      // 以及实际 pm2 进程名一致。历史上这里叫 free-proxy-api，导致
      // `pm2 start ecosystem.config.js` 会新建一个进程、而 health 修复重启的
      // 是另一个名字，两边各自跑一份。
      name: 'free-proxy-hunter-api-server',
      script: './free-proxy-hunter-api-server',
      // 用 __dirname 推导：pm2 从任意目录执行 ecosystem.config.js 都能找到子仓库。
      cwd: __dirname + '/free-proxy-hunter-api-server',
      instances: 1,
      exec_mode: 'fork',
      autorestart: true,
      restart_delay: 5000,
      max_restarts: 10,
      min_uptime: '10s',
      max_memory_restart: '512M',
      max_size: '50M',
      log_file: './logs/api-combined.log',
      out_file: './logs/api-out.log',
      error_file: './logs/api-error.log',
      log_date_format: 'YYYY-MM-DD HH:mm:ss Z',
      env: {
        GO_ENV: 'production',
        FPH_CONFIG_FILE: 'configs/config.yaml'
      },
      watch: false,
      kill_timeout: 5000,
      listen_timeout: 10000
    },

    // 前端开发服务器
    {
      name: 'free-proxy-web',
      script: 'npm',
      args: 'run dev',
      cwd: __dirname + '/free-proxy-hunter-webpage',
      instances: 1,
      exec_mode: 'fork',
      autorestart: true,
      restart_delay: 3000,
      max_restarts: 5,
      min_uptime: '10s',
      max_memory_restart: '512M',
      max_size: '50M',
      log_file: './logs/web-combined.log',
      out_file: './logs/web-out.log',
      error_file: './logs/web-error.log',
      log_date_format: 'YYYY-MM-DD HH:mm:ss Z',
      env: {
        NODE_ENV: 'development'
      },
      watch: false,
      kill_timeout: 5000
    },

    // 扫描节点不再由 pm2 托管，见 scripts/scanner-supervisor.sh。
    //
    // 2026-12-07 实测：pm2 v7 daemon 长时间运行（>13h）后积累了大量
    // `pidusage: One of the pids provided is invalid` 与 `failed to kill`，
    // 并据错误 pid 触发 `Stopping app` —— 正常运行的 scanner 被反复停掉且
    // 不按 autorestart 拉起（18:19 / 18:21 / 18:25 / 18:35 连续四次）。
    // 同一次污染也波及本机其它项目进程，属 daemon 级状态损坏，不该由本仓库
    // 用反复 pm2 delete/start 去对抗。
    //
    // 扫描节点现在由 scripts/scanner-supervisor.sh 独立监督（setsid + pid 文件
    // + 15s 轮询），`manage.sh health` 的自动修复也改为调它的 `once`。
  ]
};
