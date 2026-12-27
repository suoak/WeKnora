use strict;
use warnings;
my $fd=syscall(294,0x80800);
die "WATCH_FAILED\n" if $fd<0 || @ARGV!=2;
open(my $events,"<&=$fd") or die "WATCH_FAILED\n";
my %which;
for my $i (0,1) {
    my $path=$ARGV[$i]."\0";
    my $wd=syscall(254,$fd,$path,0x21);
    die "WATCH_FAILED\n" if $wd<0;
    $which{$wd}=$i;
}
my @counts=(0,0,0,0);
sub drain {
    while (1) {
        my $buffer='';
        my $n=sysread($events,$buffer,8192);
        if (!defined($n)) { last if $! == 11; die "WATCH_FAILED\n"; }
        last if $n==0;
        my $offset=0;
        while ($offset+16<=$n) {
            my ($wd,$mask,$cookie,$len)=unpack('i I I I',substr($buffer,$offset,16));
            die "WATCH_FAILED\n" if ($mask & 0xC000) || $offset+16+$len>$n || !exists($which{$wd});
            my $index=$which{$wd}*2;
            $counts[$index]++ if $mask & 0x20;
            $counts[$index+1]++ if $mask & 1;
            die "WATCH_FAILED\n" if $counts[$index]>1000000 || $counts[$index+1]>1000000;
            $offset+=16+$len;
        }
        die "WATCH_FAILED\n" if $offset!=$n;
    }
}
$|=1;
print "READY\n";
while (my $line=<STDIN>) {
    if ($line eq "RESET\n") { drain(); @counts=(0,0,0,0); print "RESET\n"; }
    elsif ($line eq "SNAPSHOT\n") { drain(); print join(' ',@counts)."\n"; }
    elsif ($line eq "QUIT\n") { last; }
    else { die "WATCH_FAILED\n"; }
}
