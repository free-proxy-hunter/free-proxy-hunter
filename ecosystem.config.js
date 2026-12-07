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

    // 代理扫描器
    {
      name: 'free-proxy-scanner',
      script: './free-proxy-scanner',
      cwd: __dirname + '/free-proxy-scanner',
      instances: 1,
      exec_mode: 'fork',
      autorestart: true,
      restart_delay: 10000,
      max_restarts: 5,
      min_uptime: '30s',
      max_memory_restart: '1G',
      max_size: '50M',
      log_file: './logs/scanner-combined.log',
      out_file: './logs/scanner-out.log',
      error_file: './logs/scanner-error.log',
      log_date_format: 'YYYY-MM-DD HH:mm:ss Z',
      env: {
        GO_ENV: 'production'
      },
      watch: false,
      kill_timeout: 10000,
      listen_timeout: 15000,
      stop_exit_codes: [0, 1]
    }
  ]
};
