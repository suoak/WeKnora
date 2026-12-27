"""No-database capability and numeric permission evidence in owned containers."""
import probe
import re

CAPABILITY=r'''
use strict; use warnings;
my $path='/tmp/inotify-capability-'.$<;
sysopen(my $file,$path,194,0600) or die "CAPABILITY_FAILED\n";
syswrite($file,'x')==1 or die "CAPABILITY_FAILED\n"; close($file);
my $fd=syscall(294,0x80800); die "CAPABILITY_FAILED\n" if $fd<0;
open(my $events,"<&=$fd") or die "CAPABILITY_FAILED\n";
my $name=$path."\0"; my $wd=syscall(254,$fd,$name,0x21); die "CAPABILITY_FAILED\n" if $wd<0;
sysopen(my $read,$path,0) or die "CAPABILITY_FAILED\n";
my $value=''; sysread($read,$value,1)==1 or die "CAPABILITY_FAILED\n"; close($read);
my $buffer=''; my $n=sysread($events,$buffer,8192); die "CAPABILITY_FAILED\n" unless defined($n) && $n>0;
my ($open,$access,$off)=(0,0,0);
while($off+16<=$n) {
 my ($w,$mask,$cookie,$len)=unpack('i I I I',substr($buffer,$off,16));
 die "CAPABILITY_FAILED\n" if $w!=$wd || $mask & 0xC000 || $off+16+$len>$n;
 $open++ if $mask & 0x20; $access++ if $mask & 1; $off+=16+$len;
}
die "CAPABILITY_FAILED\n" unless $off==$n && $open>0 && $access>0;
close($events); unlink($path) or die "CAPABILITY_FAILED\n";
print "INOTIFY_CAPABILITY_OK\n";
'''

NETWORK=r'''
use strict; use warnings;
open(my $dev,'<','/proc/net/dev') or die "NETWORK_FAILED\n";
while(my $line=<$dev>) { next unless $line=~/:/; my ($name)=split(/:/,$line); $name=~s/^\s+|\s+$//g; die "NETWORK_FAILED\n" unless $name eq 'lo'; }
close($dev);
for my $path ('/proc/net/route','/proc/net/ipv6_route') {
 open(my $route,'<',$path) or die "NETWORK_FAILED\n";
 while(my $line=<$route>) { my @f=split(/\s+/,$line); next unless @f; next if $f[0] eq 'Iface'; my $name=($path=~/ipv6/)?$f[-1]:$f[0]; die "NETWORK_FAILED\n" unless $name eq 'lo'; }
 close($route);
}
print "NETWORK_ISOLATION_OK\n";
'''

METADATA=r'''
use strict; use warnings;
my $role=shift(@ARGV);
die "IDENTITY_FAILED\n" unless ($role eq 'ROOT' && $< == 0 && $> == 0) || ($role eq 'NONROOT' && $< > 0 && $> == $<);
my $index=0;
for my $arg (@ARGV) {
 my $count=($arg=~s/^D://); $arg=~s/^N://;
 my @s=stat($arg); die "METADATA_FAILED\n" unless @s;
 my $entries=-1;
 if($count && -d $arg) {
  if(opendir(my $dir,$arg)) {
   $entries=0; while(defined(my $name=readdir($dir))) { $entries++ unless $name eq '.' || $name eq '..'; }
   closedir($dir);
  } else { $entries=-2; }
 }
 my $name=$arg."\0"; $!=0;
 my $rc=syscall(439,-100,$name,2,512); my $error=0+$!;
 die "ACCESS_FAILED\n" unless $rc==0 || $rc==-1;
 my $write=($rc==0)?1:0; my $link=(-l $arg)?1:0;
 print join(' ',$index++,$s[2],$s[4],$s[5],$s[3],$s[6],$s[7],$write,$link,$entries,$error)."\n";
}
'''

def checked_identity(raw,role,fail):
    uid=re.search(rb'^Uid:\s*(\d+)\s+(\d+)\s+(\d+)\s+(\d+)\s*$',raw,re.M)
    cap=re.search(rb'^CapEff:\s*([0-9a-fA-F]+)\s*$',raw,re.M)
    nnp=re.search(rb'^NoNewPrivs:\s*([01])\s*$',raw,re.M)
    if not(uid and cap and int(cap[1],16)==0 and nnp and nnp[1]==b'1'):fail('RUNTIME_PRIVILEGES_FAILED')
    ids=list(map(int,uid.groups()))
    if len(set(ids))!=1 or (role=='ROOT' and ids[0]!=0) or (role=='NONROOT' and ids[0]<=0):fail('RUNTIME_PRIVILEGES_FAILED')
    return True

def capabilities(cid,command,fail):
    command(probe.owned_exec(cid,['/bin/sh','-ceu','test -x /usr/bin/perl; test ! -e /proc/self/fd/-1; test ! -L /proc/self/fd/-1']),'RUNTIME_PERL_PRESENCE')
    for user in ('root','postgres'):
        status=command(probe.owned_exec(cid,['cat','/proc/self/status'],user=user),'RUNTIME_PRIVILEGES')
        checked_identity(status,'ROOT' if user=='root' else 'NONROOT',fail)
        value=command(probe.owned_exec(cid,['/usr/bin/perl','-e',CAPABILITY],user=user),'RUNTIME_INOTIFY_CAPABILITY')
        if value!=b'INOTIFY_CAPABILITY_OK\n':fail('RUNTIME_CAPABILITY_FAILED')
    network=command(probe.owned_exec(cid,['/usr/bin/perl','-e',NETWORK]),'RUNTIME_NETWORK')
    if network!=b'NETWORK_ISOLATION_OK\n':fail('RUNTIME_CAPABILITY_FAILED')
    return {'perl_executable':True,'inotify_init1_add_watch_open_access':True,'both_users_zero_caps':True,'both_uid_roles_confirmed':True,'network_interfaces_and_routes_loopback_only':True,'no_database_started':True}

def metadata(cid,paths,directories,command,fail):
    result={}
    for user in ('root','postgres'):
        args=[('D:' if p in directories else 'N:')+p for p in paths]
        raw=command(probe.owned_exec(cid,['/usr/bin/perl','-e',METADATA,'--','ROOT' if user=='root' else 'NONROOT',*args],user=user),'RUNTIME_PERMISSION_METADATA')
        if len(raw)>65536:fail('RUNTIME_METADATA_INVALID')
        rows=raw.splitlines()
        if len(rows)!=len(paths):fail('RUNTIME_METADATA_INVALID')
        current={}
        for i,row in enumerate(rows):
            fields=row.split()
            if len(fields)!=11 or any(not v.lstrip(b'-').isdigit() for v in fields):fail('RUNTIME_METADATA_INVALID')
            values=list(map(int,fields))
            if values[0]!=i or any(abs(x)>2**63-1 for x in values):fail('RUNTIME_METADATA_INVALID')
            write,error=values[7],values[10]
            if error in (22,38):fail('RUNTIME_ACCESS_UNAVAILABLE')
            if not(write==1 and error==0 or write==0 and error in (1,13,30)):fail('RUNTIME_ACCESS_RESULT_UNKNOWN')
            current[paths[i]]=dict(zip(('mode','uid','gid','nlink','rdev','size','writable','symlink','entries','kernel_errno'),values[1:]))
        result[user]=current
    return result
