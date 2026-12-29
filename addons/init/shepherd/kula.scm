;; Kula - GNU Shepherd service
;; Load it from /etc/shepherd.scm: (load "/etc/shepherd/kula.scm")

(use-modules (shepherd service))

;; The groups that kula was added to, such as docker for the Docker socket:
;; Shepherd sets no supplementary groups by itself.
(define (kula-supplementary-groups)
  (setgrent)
  (let loop ((groups '()))
    (let ((entry (getgrent)))
      (cond ((not entry)
             (endgrent)
             groups)
            ((member "kula" (group:mem entry))
             (loop (cons (group:name entry) groups)))
            (else
             (loop groups))))))

;; Runtime dir for an optional Unix socket under /run/kula (web.unix_socket).
;; /run is a tmpfs wiped each boot and kula does not create the socket's parent
;; dir itself. Unused in the default TCP setup; harmless if so.
(define (make-kula-runtime-directory)
  (let ((user (getpwnam "kula"))
        (directory "/run/kula"))
    (unless (file-exists? directory)
      (mkdir directory))
    (chown directory (passwd:uid user) (passwd:gid user))
    (chmod directory #o750)))

(define kula
  (service '(kula)
    #:documentation "Kula real-time monitoring daemon."
    #:start (lambda args
              (make-kula-runtime-directory)
              (apply (make-forkexec-constructor
                      '("/usr/bin/kula"
                        "--config" "/etc/kula/config.yaml" "serve")
                      #:user "kula"
                      #:group "kula"
                      #:supplementary-groups (kula-supplementary-groups)
                      #:directory "/var/lib/kula"
                      #:log-file "/var/log/kula.log")
                     args))
    #:stop (make-kill-destructor)
    #:respawn? #t
    #:respawn-delay 5))

(register-services (list kula))
(start-in-the-background '(kula))
